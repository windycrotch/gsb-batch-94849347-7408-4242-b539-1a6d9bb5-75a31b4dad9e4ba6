package player

import (
	"sync"

	"github.com/dhulihan/grump/library"
)

// MockAudioPlayer is an AudioPlayer implementation suitable for tests. Every
// controller it hands out is tracked, so tests can assert that old controllers
// were stopped when playback moved to another track.
type MockAudioPlayer struct {
	mu sync.Mutex

	// controllers returned by Play, in creation order
	controllers []*MockAudioController

	// PlayError, when non-nil, is returned by Play instead of a controller.
	PlayError error
}

// NewMockAudioPlayer --
func NewMockAudioPlayer() *MockAudioPlayer {
	return &MockAudioPlayer{}
}

// Play a track and return a controller that lets you perform changes to a
// running track.
func (bmp *MockAudioPlayer) Play(track library.Track, repeat bool) (AudioController, error) {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()

	if bmp.PlayError != nil {
		return nil, bmp.PlayError
	}

	c := &MockAudioController{
		player: bmp,
		track:  track,
	}
	bmp.controllers = append(bmp.controllers, c)
	return c, nil
}

// Controllers returns every controller this player has created.
func (bmp *MockAudioPlayer) Controllers() []*MockAudioController {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()

	out := make([]*MockAudioController, len(bmp.controllers))
	copy(out, bmp.controllers)
	return out
}

// ActiveControllers returns the controllers that have not been stopped.
func (bmp *MockAudioPlayer) ActiveControllers() []*MockAudioController {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()

	var out []*MockAudioController
	for _, c := range bmp.controllers {
		if !c.Stopped() {
			out = append(out, c)
		}
	}
	return out
}

// MockAudioController is a thread-safe test double for a playing audio stream.
type MockAudioController struct {
	player *MockAudioPlayer

	mu sync.Mutex

	track library.Track

	// state is returned by PlayState; tests can mutate it through SetState.
	state PlayState

	paused  bool
	stopped bool
}

// Track returns the track this controller was created for.
func (p *MockAudioController) Track() library.Track {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.track
}

// SetState sets the PlayState reported by PlayState.
func (p *MockAudioController) SetState(state PlayState) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.state = state
}

func (p *MockAudioController) Paused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.paused
}

// PauseToggle toggles the paused flag and returns the new paused state.
func (p *MockAudioController) PauseToggle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.paused = !p.paused
	return p.paused
}

func (p *MockAudioController) PlayState() (PlayState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.state, nil
}

func (p *MockAudioController) SeekForward() error  { return nil }
func (p *MockAudioController) SeekBackward() error { return nil }
func (p *MockAudioController) SpeedUp()            {}
func (p *MockAudioController) SpeedDown()          {}

// Stop marks the controller stopped. A stopped controller must never be used
// to drive playback again; callers can assert on Stopped to prove old tracks
// were released.
func (p *MockAudioController) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.stopped = true
}

// Stopped reports whether Stop has been called.
func (p *MockAudioController) Stopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.stopped
}

func (p *MockAudioController) VolumeUp()   {}
func (p *MockAudioController) VolumeDown() {}
