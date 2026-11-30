package library

import (
	"context"
	"sync"
)

// MockAudioLibrary is an in-memory AudioShelf for tests. SaveTrack persists
// changes into its internal track slice (so the "disk" state is observable) and
// DeleteTrack removes the matching track. Failures can be injected through
// SaveError / DeleteError to exercise write-failure paths.
type MockAudioLibrary struct {
	mu sync.Mutex

	tracks []Track

	// SaveError, when non-nil, is returned by SaveTrack and no state changes.
	SaveError error
	// DeleteError, when non-nil, is returned by DeleteTrack and no state changes.
	DeleteError error

	// SaveCount records how many times SaveTrack was called.
	SaveCount int
	// DeleteCount records how many times DeleteTrack was called.
	DeleteCount int
}

// NewMockAudioLibrary builds an in-memory shelf seeded with tracks.
func NewMockAudioLibrary(tracks []Track) *MockAudioLibrary {
	// copy so later slice mutations cannot mutate the caller's data
	seed := make([]Track, len(tracks))
	copy(seed, tracks)

	return &MockAudioLibrary{tracks: seed}
}

// Tracks returns a copy of the tracks currently held by the shelf.
func (l *MockAudioLibrary) Tracks() []Track {
	l.mu.Lock()
	defer l.mu.Unlock()

	out := make([]Track, len(l.tracks))
	copy(out, l.tracks)
	return out
}

func (l *MockAudioLibrary) LoadTracks() (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return uint64(len(l.tracks)), nil
}

func (l *MockAudioLibrary) LoadTrack(ctx context.Context, location string) (*Track, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for i := range l.tracks {
		if l.tracks[i].Path == location {
			track := l.tracks[i]
			return &track, nil
		}
	}
	return nil, nil
}

// SaveTrack stores track in the shelf at its matching path. On SaveError the
// call fails and the stored state is left untouched.
func (l *MockAudioLibrary) SaveTrack(ctx context.Context, prev, track *Track) (*Track, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.SaveCount++

	if l.SaveError != nil {
		return nil, l.SaveError
	}

	if track == nil {
		return nil, nil
	}

	for i := range l.tracks {
		if l.tracks[i].Path == track.Path {
			l.tracks[i] = *track
			saved := *track
			return &saved, nil
		}
	}
	// unknown path: append, mirroring an upsert
	l.tracks = append(l.tracks, *track)
	saved := *track
	return &saved, nil
}

// DeleteTrack removes track from the shelf by path. On DeleteError the call
// fails and the stored state is left untouched.
func (l *MockAudioLibrary) DeleteTrack(ctx context.Context, track *Track) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.DeleteCount++

	if l.DeleteError != nil {
		return l.DeleteError
	}

	if track == nil {
		return nil
	}

	for i := range l.tracks {
		if l.tracks[i].Path == track.Path {
			l.tracks = append(l.tracks[:i], l.tracks[i+1:]...)
			return nil
		}
	}
	return nil
}
