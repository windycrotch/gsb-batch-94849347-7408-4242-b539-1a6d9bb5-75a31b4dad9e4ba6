package main

import (
	"fmt"
	"os"
	"runtime/debug"

	"github.com/alexflint/go-arg"
)

var Commit = func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
	}

	return ""
}()

type args struct {
	Rom        string `arg:"positional,required" help:"Path to the ROM file"`
	Screenshot string `arg:"required,--img" help:"path of in-game screenshot" placeholder:"<SCREENSHOT>"`
	Output     string `arg:"--output" help:"output file prefix; .png extension is preserved" default:"out.png" placeholder:"<FILE>"`
	Parallel   bool   `arg:"--parallel" help:"scan the eight horizontal shifts concurrently (default: serial)"`
}

func (args) Description() string {
	return "GBGraphics - extract graphics from Gameboy ROM using a screenshot"
}

func (args) Version() string {
	return "Version (git commit):" + Commit
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(cliArgs []string) error {
	var userInput args

	parser, err := arg.NewParser(arg.Config{}, &userInput)
	if err != nil {
		return fmt.Errorf("invalid argument configuration: %w", err)
	}

	if err := parser.Parse(cliArgs); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}

	if userInput.Rom == "" {
		return fmt.Errorf("no ROM specified")
	}

	// Validate every input and the output destination before producing any
	// output file, so an invalid invocation leaves the output directory
	// untouched apart from having stale temp files swept away.
	img, err := loadScreenshot(userInput.Screenshot)
	if err != nil {
		return err
	}

	rom, err := loadROM(userInput.Rom)
	if err != nil {
		return err
	}

	if _, err := prepareOutputDirectory(userInput.Output); err != nil {
		return err
	}

	results, err := runScans(img, rom, pipelineConfig{parallel: userInput.Parallel})
	if err != nil {
		return err
	}

	// Deterministic, order-independent logging: one record per shift in 0..7.
	logShiftRecords(results)

	// Merge every scan by ROM byte offset: one output file per unique offset.
	offsets := mergeOffsets(results)

	for _, offset := range offsets {
		if err := processTile(userInput.Output, offset, rom); err != nil {
			return err
		}
	}

	fmt.Printf("done: %d unique tile file(s) written with prefix %q\n",
		len(offsets), userInput.Output)

	return nil
}
