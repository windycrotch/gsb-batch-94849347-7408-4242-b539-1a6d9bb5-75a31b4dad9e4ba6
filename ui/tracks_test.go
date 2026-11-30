package ui

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dhulihan/grump/library"
	"github.com/dhulihan/grump/player"
	"github.com/stretchr/testify/suite"
)

type TrackPageSuite struct {
	suite.Suite
}

func TestTrackPageSuite(t *testing.T) {
	suite.Run(t, new(TrackPageSuite))
}

// newTestPage builds a headless TrackPage (no tview Application, so table
// mutations run inline) wired to stateful mocks. The returned context is
// cancelled by TearDownTest; only tests that call Page() start the poller.
func (s *TrackPageSuite) newTestPage(tracks ...library.Track) (*TrackPage, *player.MockAudioPlayer, *library.MockAudioLibrary, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())

	if len(tracks) == 0 {
		tracks = s.mockTracks(5)
	}

	pl := player.NewMockAudioPlayer()
	shelf := library.NewMockAudioLibrary(tracks)
	page := NewTrackPage(ctx, shelf, pl)
	// mirror what Page() does so headless tests can assert on table cells
	page.populateTrackTable()

	return page, pl, shelf, cancel
}

func (s *TrackPageSuite) mockTracks(n int) []library.Track {
	tracks := make([]library.Track, n)
	for i := 1; i <= n; i++ {
		tracks[i-1] = library.Track{
			Title: fmt.Sprintf("Mock Track %d", i),
			Path:  fmt.Sprintf("mock-track-path-%d", i),
		}
	}
	return tracks
}

// activeController returns the single controller a page should have while
// playing, and fails the test if the player has more than one live controller.
func (s *TrackPageSuite) activeController(pl *player.MockAudioPlayer) *player.MockAudioController {
	active := pl.ActiveControllers()
	if !s.Len(active, 1, "expected exactly one live controller") {
		return nil
	}
	return active[0]
}

// TestSinglePlayBaseline guards the original behavior: choosing a row starts
// that exact track, highlights that row, and creates one controller.
func (s *TrackPageSuite) TestSinglePlayBaseline() {
	page, pl, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(2, 0)

	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(2, sess.row, "highlighted row must match the played row")
	s.Equal("mock-track-path-2", sess.track.Path, "session track must be row 2's track")

	ctrl := s.activeController(pl)
	if ctrl != nil {
		s.Equal("mock-track-path-2", ctrl.Track().Path, "controller must play row 2's track")
		s.False(ctrl.Stopped(), "controller must be live")
	}

	selRow, _ := page.trackList.GetSelection()
	s.Equal(2, selRow, "table highlight must follow the playing row")
}

// TestPauseToggle keeps the original pause behavior: pause flips the
// controller's paused state without changing track ownership.
func (s *TrackPageSuite) TestPauseToggle() {
	page, pl, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(1, 0)
	before := page.tracks[0]

	ctrl := s.activeController(pl)
	if ctrl == nil {
		return
	}
	s.False(ctrl.Paused())

	page.pauseToggle()
	s.True(ctrl.Paused())
	page.pauseToggle()
	s.False(ctrl.Paused())

	// ownership is untouched by pause
	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(1, sess.row)
	s.Equal(before.Path, sess.track.Path)
}

// TestRapidSkipsStayConsistent is the core acceptance path: many skips in
// quick succession must always leave row == controller track == session track,
// with every previous controller stopped and released.
func (s *TrackPageSuite) TestRapidSkipsStayConsistent() {
	page, pl, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(1, 0)

	// hammer skips from both directions, including wraparound at both ends
	for i := 0; i < 50; i++ {
		page.skip(1)
	}
	for i := 0; i < 50; i++ {
		page.skip(-1)
	}
	// interleave rapid, racy-looking transitions
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); page.skip(1) }()
		go func() { defer wg.Done(); page.cellChosen(3, 0) }()
	}
	wg.Wait()

	sess, ok := page.currentSession()
	s.True(ok, "a session must remain after skips")

	// exactly one controller alive, and it belongs to the session row
	active := pl.ActiveControllers()
	if s.Len(active, 1, "only one controller may survive rapid skips") {
		s.Equal(sess.track.Path, active[0].Track().Path)
	}

	// every controller ever created except the current one was stopped
	for _, c := range pl.Controllers() {
		if c != active[0] {
			s.True(c.Stopped(), "old controller must have been stopped")
		}
	}

	// row / cache / controller / highlight all name the same song
	s.GreaterOrEqual(sess.row, 1)
	s.LessOrEqual(sess.row, len(page.tracks))
	s.Equal(page.tracks[sess.row-1].Path, sess.track.Path)
	s.Equal(active[0].Track().Path, page.tracks[sess.row-1].Path)

	selRow, _ := page.trackList.GetSelection()
	s.Equal(sess.row, selRow, "highlight must match the playing row")
}

// TestSkipWraparound covers the original wrap semantics at both list ends.
func (s *TrackPageSuite) TestSkipWraparound() {
	page, _, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(1, 0)
	page.skip(-1) // off the beginning -> wrap to last
	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(5, sess.row)

	page.skip(1) // off the end -> wrap to first
	sess, ok = page.currentSession()
	s.True(ok)
	s.Equal(1, sess.row)
}

// TestDeleteCurrentShrinksAndContinues: deleting the playing track stops its
// controller, shrinks cache and table together, and resumes with the next
// track without pointing at the removed item.
func (s *TrackPageSuite) TestDeleteCurrentShrinksAndContinues() {
	page, pl, shelf, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(2, 0) // play Mock Track 2
	deletedPath := "mock-track-path-2"

	err := page.deleteTrack(context.Background())
	s.NoError(err)

	// cache shrank and the deleted song is gone
	s.Len(page.tracks, 4, "in-memory cache must shrink")
	for _, tr := range page.tracks {
		s.NotEqual(deletedPath, tr.Path, "deleted track must not remain in cache")
	}

	// shelf ("disk") shrank in lockstep
	s.Len(shelf.Tracks(), 4, "shelf must shrink with the cache")
	s.Equal(1, shelf.DeleteCount)

	// table shrank by one (5 data rows + header = 5 rows after removal)
	s.Equal(5, page.trackList.GetRowCount(), "table row count must shrink")

	// playback continued with the track that shifted into row 2 (was row 3)
	sess, ok := page.currentSession()
	s.True(ok, "playback must continue after delete")
	s.Equal(2, sess.row)
	s.Equal("mock-track-path-3", sess.track.Path)

	active := pl.ActiveControllers()
	if s.Len(active, 1, "exactly one controller after delete+continue") {
		s.Equal("mock-track-path-3", active[0].Track().Path)
	}

	selRow, _ := page.trackList.GetSelection()
	s.Equal(2, selRow, "highlight must land on the continued track")
}

// TestDeleteLastTrackClampsToNewLast: removing the final row must not leave
// the selection or session pointing past the shrunken list.
func (s *TrackPageSuite) TestDeleteLastTrackClampsToNewLast() {
	page, pl, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(5, 0)
	err := page.deleteTrack(context.Background())
	s.NoError(err)

	s.Len(page.tracks, 4)
	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(4, sess.row, "session must clamp to the new last row")
	s.Equal("mock-track-path-4", sess.track.Path)
	s.Len(pl.ActiveControllers(), 1)
}

// TestDeleteDownToEmpty: deleting the only remaining track leaves an empty,
// coherent list with no controller, rather than an error or dangling row.
func (s *TrackPageSuite) TestDeleteDownToEmpty() {
	tracks := s.mockTracks(1)
	page, pl, shelf, cancel := s.newTestPage(tracks...)
	defer cancel()

	page.cellChosen(1, 0)
	err := page.deleteTrack(context.Background())
	s.NoError(err)

	s.Empty(page.tracks)
	s.Empty(shelf.Tracks())
	s.Equal(1, page.trackList.GetRowCount(), "only the header row remains")
	_, ok := page.currentSession()
	s.False(ok, "no session may remain on an empty list")
	s.Empty(pl.ActiveControllers(), "controller must be released")

	// operations on the empty list must not panic or go out of bounds
	s.NotPanics(func() { page.skip(1) })
	s.NotPanics(func() { page.skip(-1) })
	_, ok = page.currentSession()
	s.False(ok)
}

// TestSetScoreWritesThroughToShelfAndCache: a successful rating write updates
// the shelf, cache and table row for the same song that is playing.
func (s *TrackPageSuite) TestSetScoreWritesThroughToShelfAndCache() {
	page, _, shelf, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(3, 0)
	s.Equal(uint8(0), page.tracks[2].Rating)

	page.SetScore(Score50)

	s.Equal(uint8(Rating50), page.tracks[2].Rating, "cache must hold the new rating")
	stored, err := shelf.LoadTrack(context.Background(), "mock-track-path-3")
	s.NoError(err)
	if s.NotNil(stored) {
		s.Equal(uint8(Rating50), stored.Rating, "shelf must persist the new rating")
	}

	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(uint8(Rating50), sess.track.Rating, "session must carry the new rating")

	ratingCell := page.trackList.GetCell(3, columnRating)
	s.Equal(Score50, ratingCell.Text, "table must display the new rating")
}

// TestSetScoreFailureKeepsUiAndDiskConsistent: when the file cannot be written
// the visible rating must stay at its previous value and an error must be
// surfaced — no silent UI/disk divergence.
func (s *TrackPageSuite) TestSetScoreFailureKeepsUiAndDiskConsistent() {
	page, _, shelf, cancel := s.newTestPage()
	defer cancel()

	writeErr := errors.New("permission denied: file is read-only")
	shelf.SaveError = writeErr

	page.cellChosen(1, 0)
	page.SetScore(Score40)

	// rating unchanged everywhere the user can observe it
	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(uint8(0), sess.track.Rating, "session rating must remain unchanged on failure")
	s.Equal(uint8(0), page.tracks[0].Rating, "cache rating must remain unchanged on failure")

	stored, err := shelf.LoadTrack(context.Background(), "mock-track-path-1")
	s.NoError(err)
	if s.NotNil(stored) {
		s.Equal(uint8(0), stored.Rating, "disk rating must remain unchanged")
	}

	ratingCell := page.trackList.GetCell(1, columnRating)
	s.Equal(Score00, ratingCell.Text, "table rating must remain unchanged on failure")
	// row must remain in the playing (tertiary) color, not be reset
	s.Equal(theme.TertiaryTextColor, page.trackList.GetCell(1, columnArtist).Color)

	// the failure was surfaced, not swallowed
	s.Contains(page.logBox.GetText(false), "could not save rating")

	// after the file becomes writable again, the next change goes through and
	// ownership is still intact
	shelf.SaveError = nil
	page.SetScore(Score30)
	s.Equal(uint8(Rating30), page.tracks[0].Rating)
}

// TestScoreFollowsOwnershipAfterSkip: the original bug wrote the old track's
// rating onto whatever track happened to occupy its cache slot after a skip.
// A rating set after a skip must land on the song actually playing.
func (s *TrackPageSuite) TestScoreFollowsOwnershipAfterSkip() {
	page, _, shelf, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(1, 0)
	page.skip(1) // now Mock Track 2 at row 2
	page.SetScore(Score20)

	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal("mock-track-path-2", sess.track.Path)
	s.Equal(uint8(Rating20), sess.track.Rating)
	s.Equal(uint8(Rating20), page.tracks[1].Rating, "rating belongs to the new track")
	s.Equal(uint8(0), page.tracks[0].Rating, "the old track must not receive the rating")

	stored, err := shelf.LoadTrack(context.Background(), "mock-track-path-2")
	s.NoError(err)
	if s.NotNil(stored) {
		s.Equal(uint8(Rating20), stored.Rating)
	}
}

// TestNaturalEndVsManualSkipRace: a Finished poll and a manual skip landing at
// the same moment must converge on one session with one live controller.
func (s *TrackPageSuite) TestNaturalEndVsManualSkipRace() {
	page, pl, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(1, 0)
	first := s.activeController(pl)
	if first == nil {
		return
	}
	first.SetState(player.PlayState{Finished: true})

	// fire the natural-end poller path and manual skips concurrently, many
	// times, to force every interleaving
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); page.checkCurrentlyPlaying() }()
		go func() { defer wg.Done(); page.skip(1) }()
	}
	wg.Wait()

	active := pl.ActiveControllers()
	if s.Len(active, 1, "the race must converge on exactly one controller") {
		sess, ok := page.currentSession()
		s.True(ok)
		s.Equal(active[0].Track().Path, sess.track.Path)
		s.Equal(page.tracks[sess.row-1].Path, sess.track.Path)
	}

	// only the final controller may be un-stopped
	stopped := 0
	for _, c := range pl.Controllers() {
		if c.Stopped() {
			stopped++
		}
	}
	s.Equal(len(pl.Controllers())-1, stopped, "all but the final controller were released")
}

// TestNaturalEndAutoAdvancesOnce: a finished controller triggers exactly one
// automatic advance even if the poller observes Finished repeatedly.
func (s *TrackPageSuite) TestNaturalEndAutoAdvancesOnce() {
	page, pl, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(1, 0)
	first := s.activeController(pl)
	if first == nil {
		return
	}
	first.SetState(player.PlayState{Finished: true})

	// repeated polls while the same controller reports finished
	page.checkCurrentlyPlaying()
	page.checkCurrentlyPlaying()
	page.checkCurrentlyPlaying()

	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(2, sess.row, "natural end advances exactly one track")
	s.Equal("mock-track-path-2", sess.track.Path)

	// first controller stopped, exactly one replacement active
	s.True(first.Stopped())
	active := pl.ActiveControllers()
	if s.Len(active, 1) {
		s.Equal("mock-track-path-2", active[0].Track().Path)
	}
}

// TestNaturalEndAtLastTrackWraps: auto-advance from the final track wraps to
// the first rather than going out of bounds.
func (s *TrackPageSuite) TestNaturalEndAtLastTrackWraps() {
	page, _, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(5, 0)
	ctrl := s.activeController(page.player.(*player.MockAudioPlayer))
	if ctrl == nil {
		return
	}
	ctrl.SetState(player.PlayState{Finished: true})
	page.checkCurrentlyPlaying()

	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(1, sess.row)
	s.Equal("mock-track-path-1", sess.track.Path)
}

// TestStopReleasesController: escape/stop clears the session, releases the
// controller and clears the row's playing icon.
func (s *TrackPageSuite) TestStopReleasesController() {
	page, pl, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(2, 0)
	ctrl := s.activeController(pl)

	page.stopCurrentlyPlaying()

	if ctrl != nil {
		s.True(ctrl.Stopped())
	}
	_, ok := page.currentSession()
	s.False(ok)
	s.Empty(pl.ActiveControllers())
	// stopping restores the row's default (primary) text color rather than
	// leaving it in the playing highlight
	s.Equal(theme.PrimaryTextColor, page.trackList.GetCell(2, columnArtist).Color)
}

// TestDeleteFailureLeavesPlaybackIntact: if the file cannot be removed, the
// controller, session and list remain coherent and playback is restarted on
// the same track rather than leaving the user on a dead session.
func (s *TrackPageSuite) TestDeleteFailureLeavesPlaybackIntact() {
	page, pl, shelf, cancel := s.newTestPage()
	defer cancel()

	shelf.DeleteError = errors.New("permission denied")
	page.cellChosen(2, 0)
	original := s.activeController(pl)

	err := page.deleteTrack(context.Background())
	s.Error(err)

	s.Len(page.tracks, 5, "cache must not shrink on failed delete")
	s.Len(shelf.Tracks(), 5)
	// the locked-file retry path attempts the removal twice
	s.Equal(2, shelf.DeleteCount)

	// the original controller was released for the retry and never resumed
	if original != nil {
		s.True(original.Stopped(), "released controller must not keep producing sound")
	}

	// playback was rebuilt on the same song: exactly one live controller, and
	// the session still names the track that could not be deleted
	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(2, sess.row)
	s.Equal("mock-track-path-2", sess.track.Path)

	active := pl.ActiveControllers()
	if s.Len(active, 1, "a single replacement controller plays the same track") {
		s.Equal("mock-track-path-2", active[0].Track().Path)
	}
}

// TestPlaybackErrorDoesNotCorruptSession: an unplayable file must not leave a
// half-built session pointing at a nil controller.
func (s *TrackPageSuite) TestPlaybackErrorDoesNotCorruptSession() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pl := player.NewMockAudioPlayer()
	pl.PlayError = errors.New("cannot open audio device")
	shelf := library.NewMockAudioLibrary(s.mockTracks(3))
	page := NewTrackPage(ctx, shelf, pl)

	page.cellChosen(1, 0)
	_, ok := page.currentSession()
	s.False(ok, "failed playback must not create a session")
	s.Empty(pl.ActiveControllers())

	// recovering with a working player on the same page still works
	pl.PlayError = nil
	page.cellChosen(2, 0)
	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(2, sess.row)
}

// TestPagePollerLifecycle: starting the page spawns one poller that observes
// finish events and exits cleanly when the context is cancelled, without data
// races or leaked sessions.
func (s *TrackPageSuite) TestPagePollerLifecycle() {
	ctx, cancel := context.WithCancel(context.Background())

	pl := player.NewMockAudioPlayer()
	shelf := library.NewMockAudioLibrary(s.mockTracks(3))
	page := NewTrackPage(ctx, shelf, pl)
	page.Page(ctx)

	page.cellChosen(1, 0)
	ctrl := s.activeController(pl)
	if ctrl != nil {
		ctrl.SetState(player.PlayState{Finished: true})
	}
	// wait for the poller to notice natural end (poll interval is 500ms)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sess, ok := page.currentSession(); ok && sess.row == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	sess, ok := page.currentSession()
	s.True(ok)
	s.Equal(2, sess.row, "poller must auto-advance on natural end")

	cancel()
	time.Sleep(20 * time.Millisecond) // allow the poller goroutine to observe cancel
}

// TestScoreDisplayUnchanged guards the original rating display mapping.
func (s *TrackPageSuite) TestScoreDisplayUnchanged() {
	page, _, _, cancel := s.newTestPage()
	defer cancel()

	page.cellChosen(1, 0)
	page.SetScore(Score10)
	s.Equal(Score10, page.trackList.GetCell(1, columnRating).Text)

	page.SetScore(Score05)
	s.Equal(Score05, page.trackList.GetCell(1, columnRating).Text)
}

// TestShuffleSkipStaysInRange: shuffle mode must never index outside the
// current list (the old rand.Intn(0) path panicked on an empty list).
func (s *TrackPageSuite) TestShuffleSkipStaysInRange() {
	page, _, _, cancel := s.newTestPage()
	defer cancel()

	page.shuffleToggle()
	page.cellChosen(1, 0)

	for i := 0; i < 30; i++ {
		s.NotPanics(func() { page.skip(1) })
		sess, ok := page.currentSession()
		s.True(ok)
		s.GreaterOrEqual(sess.row, 1)
		s.LessOrEqual(sess.row, len(page.tracks))
	}
}
