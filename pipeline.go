package main

import (
	"fmt"
	"image"
	"sync"
)

// pipelineConfig controls how the eight shift scans are scheduled. Serial and
// parallel modes must yield byte-identical file sets and logs; the mode exists
// only to exercise both code paths in tests.
type pipelineConfig struct {
	parallel bool
}

// runScans evaluates shifts 0..7 and returns their results indexed by shift
// number. In parallel mode a fixed-size worker pool performs the independent
// scans, but results are written to pre-allocated slots and afterwards read
// back in shift order, so the merged offsets and log output are identical to a
// purely serial run.
func runScans(img image.Image, rom []byte, cfg pipelineConfig) ([]shiftResult, error) {
	results := make([]shiftResult, maxShiftX+1)

	if !cfg.parallel {
		for shift := 0; shift <= maxShiftX; shift++ {
			result, err := scanShift(img, rom, shift)
			if err != nil {
				return nil, err
			}
			results[shift] = result
		}

		return results, nil
	}

	type scanJob struct {
		shift int
	}

	jobs := make(chan scanJob)
	var wg sync.WaitGroup

	workerCount := maxShiftX + 1
	for worker := 0; worker < workerCount; worker++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for job := range jobs {
				result, err := scanShift(img, rom, job.shift)
				if err == nil {
					results[job.shift] = result
				} else {
					results[job.shift] = shiftResult{shift: job.shift, err: err}
				}
			}
		}()
	}

	for shift := 0; shift <= maxShiftX; shift++ {
		jobs <- scanJob{shift: shift}
	}
	close(jobs)
	wg.Wait()

	for shift := range results {
		if results[shift].err != nil {
			return nil, results[shift].err
		}
	}

	return results, nil
}

// logShiftRecords prints one deterministic line per shift. It is always invoked
// in shift order, regardless of how the scans were scheduled.
func logShiftRecords(results []shiftResult) {
	for _, result := range results {
		fmt.Printf("shift %d: %d unique ROM offset(s)%s\n",
			result.shift, len(result.offsets), missingSuffix(result.missing))
	}
}

func missingSuffix(missing int) string {
	if missing == 0 {
		return ""
	}

	return fmt.Sprintf(" (%d screenshot tile(s) not found in ROM)", missing)
}
