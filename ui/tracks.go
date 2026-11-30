package ui

import (
	"context"
	"fmt"
	"math/rand"
	"runtime"
	"sync"
	"time"

	"github.com/dhulihan/grump/library"
	"github.com/dhulihan/grump/player"
	"github.com/gdamore/tcell"
	"github.com/rivo/tview"
	log "github.com/sirupsen/logrus"
)

func init() {
	rand.Seed(time.Now().UTC().UnixNano())
}

type trackTarget int

const (
	columnStatus = iota
	columnArtist
	columnAlbum
	columnTrack
	columnRating

	// check audio progess at this interval
	checkAudioMillis = 500

	// track target types
	playing trackTarget = iota
	hovered
)

// playSession binds together everything that belongs to one logical playback:
// the controller producing sound, the track whose metadata is being written
// back, and the highlighted table row. A session is immutable in its identity
// (id/row/track) for its whole life; replacing the track always means tearing
// the session down and starting a new one.
type playSession struct {
	// id is unique per session and increments on every playback transition.
	// It is retained for staleness checks and debugging.
	id uint64

	controller player.AudioController
	track      library.Track
	row        int

	// finishedLatch ensures the natural-end auto-advance fires at most once
	// per session, even if the poller observes Finished repeatedly.
	finishedLatch bool
}

// TrackPage is a page that displays playable audio tracks
type TrackPage struct {
	// mu guards every field below that describes playback or list state. All
	// playback lifecycle transitions (play, pause, skip, score write-back,
	// delete, natural-end advance) hold mu, so at any moment the highlighted
	// row, the live controller and the track receiving metadata writes refer
	// to the same song and only one controller can be active.
	mu sync.Mutex

	// TODO: extract this to a something ui-agnostic
	shelf  library.AudioShelf
	tracks []library.Track
	player player.AudioPlayer

	// session is the single currently active playback session, or nil when
	// nothing is playing.
	session   *playSession
	sessionID uint64

	// playStateMu serializes playStateBox redraws coming from concurrent
	// checkCurrentlyPlaying polls in headless mode. It is never held while
	// mu is taken, so it cannot participate in a lock cycle. In production
	// QueueUpdateDraw already funnels draws onto the single UI thread.
	playStateMu sync.Mutex

	shuffle bool

	// layout
	left         *tview.List
	center       *tview.Flex
	logBox       *tview.TextView
	trackList    *tview.Table
	playStateBox *tview.Table
	statusBox    *tview.Table
	editForm     *tview.Form
}

// NewTrackPage generates the track page
func NewTrackPage(ctx context.Context, shelf library.AudioShelf, pl player.AudioPlayer) *TrackPage {
	// allow construction outside of Start (e.g. unit tests) where the package
	// globals have not been initialized
	if theme == nil {
		theme = defaultTheme()
	}

	// Create the basic objects.
	trackList := tview.NewTable().SetBorders(true).SetBordersColor(theme.BorderColor)

	playStateBox := tview.NewTable()
	playStateBox.SetBorder(true).SetBorderColor(theme.BorderColor)

	p := &TrackPage{
		shelf:        shelf,
		tracks:       shelf.Tracks(),
		player:       pl,
		logBox:       statusBar,
		trackList:    trackList,
		playStateBox: playStateBox,
		statusBox:    tview.NewTable(),
	}

	// fallback log sink so headless tests and pages built before Start() do not
	// dereference a nil status bar
	if p.logBox == nil {
		p.logBox = tview.NewTextView()
	}

	return p
}

// Page populates the layout for the track page
func (t *TrackPage) Page(ctx context.Context) tview.Primitive {
	t.populateTrackTable()

	t.trackList.
		// fired on Escape, Tab, or Backtab key
		SetDoneFunc(func(key tcell.Key) {
			log.Debugf("done func firing, key [%v]", key)
		}).
		SetSelectable(true, false).SetSelectedFunc(t.cellChosen).SetSelectedStyle(theme.SecondaryTextColor, theme.PrimitiveBackgroundColor, tcell.AttrNone)

	t.trackList.SetInputCapture(t.inputCapture)

	if editForm != nil {
		editForm.SetCancelFunc(t.editCancel)
	}

	main := tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(t.trackList, 0, 3, true).
		AddItem(t.playStateBox, 5, 1, false).
		AddItem(t.statusBox, 1, 1, false).
		AddItem(t.logBox, 1, 1, false)

	// Create the layout.
	flex := tview.NewFlex().
		AddItem(main, 0, 3, true)

	t.welcome()

	// one outstanding goroutine that tracks audio progress
	go t.audioPlaying(ctx)

	return flex
}

// main key input handler for this page
func (t *TrackPage) inputCapture(event *tcell.EventKey) *tcell.EventKey {
	// placeholder nil check for convenience
	log.Tracef("input capture firing, name [%s] key [%d] rune [%s]", event.Name(), event.Key(), string(event.Rune()))

	globalInputCapture(event)

	switch event.Key() {
	case tcell.KeyRune:
		// attempt to use rune as string
		s := string(event.Rune())
		switch s {
		case "D":
			t.describe(hovered)
		}
	}

	// something is currently playing, handle that
	if t.hasActiveSession() {
		return t.currentlyPlayingInputCapture(event)
	}

	return event
}

// hasActiveSession reports whether a playback session exists.
func (t *TrackPage) hasActiveSession() bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.session != nil
}

// withController runs f against the active controller while holding the
// playback lock. It is a no-op when nothing is playing, which keeps
// volume/speed/seek keys safe against a session ending at the same moment.
func (t *TrackPage) withController(f func(player.AudioController)) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.session == nil {
		return
	}
	f(t.session.controller)
}

// track fetches a track
func (t *TrackPage) track(target trackTarget) (*library.Track, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	switch target {
	case playing:
		if t.session == nil {
			return nil, fmt.Errorf("no track currently playing")
		}

		// return a copy: callers must never be able to mutate the session's
		// track outside of a locked, write-back-checked transition
		track := t.session.track
		log.WithField("track", track).Debug("track targeted")
		return &track, nil
	case hovered:
		// TODO: hovered does not work yet
		row, column := t.trackList.GetOffset()
		if row < 0 || row >= len(t.tracks) {
			return nil, fmt.Errorf("hovered row out of range: %d (length %d)", row, len(t.tracks))
		}
		track := t.tracks[row]
		log.WithFields(log.Fields{"row": row, "column": column}).Debug("currently hovered track")

		return &track, nil
	default:
		return nil, fmt.Errorf("trackTarget not supported: %v", target)
	}
}

func (t *TrackPage) describe(target trackTarget) {
	track, err := t.track(target)
	if err != nil {
		log.WithError(err).Error("could not target track")
		return
	}

	log.WithFields(log.Fields{
		"title":       track.Title,
		"album":       track.Album,
		"artist":      track.Artist,
		"rating":      track.Rating,
		"ratingEmail": track.RatingEmail,
		"score":       Score(track.Rating),
		"playCount":   track.PlayCount,
	}).Info("describing track")
}

// inputDone is used to enhance to form input movement
func (t *TrackPage) inputDone(key tcell.Key) {
	log.Tracef("modal input capture firing, key [%d] %s", key, tcell.KeyNames[key])
	// perform this asynchronously to avoid weird focus state where the
	// InputField holds on to focus
	t.queueDraw(func() {
		switch key {
		case tcell.KeyEnter:
			t.save()
			if pages != nil {
				pages.HidePage("edit")
			}
			if editForm != nil {
				editForm.Blur()
			}
		case tcell.KeyEscape:
			if pages != nil {
				pages.HidePage("edit")
			}
			if editForm != nil {
				editForm.Blur()
			}
		case tcell.KeyUp:
			if editForm != nil {
				fi, _ := editForm.GetFocusedItemIndex()
				index := fi - 1
				editForm.SetFocus(index)
				if app != nil {
					app.SetFocus(editForm)
				}
			}
		case tcell.KeyDown:
			if editForm != nil {
				fi, _ := editForm.GetFocusedItemIndex()
				index := fi + 1
				editForm.SetFocus(index)
				if app != nil {
					app.SetFocus(editForm)
				}
			}
		}
	})
}

func (t *TrackPage) editCancel() {
	if pages != nil {
		pages.SwitchToPage("tracks")
	}

	// unpause
	t.mu.Lock()
	paused := t.session != nil && t.session.controller.Paused()
	t.mu.Unlock()
	if paused {
		t.pauseToggle()
	}
}

func (t *TrackPage) edit(target trackTarget) {
	log.Debug("editing track")

	track, err := t.track(target)
	if err != nil {
		log.WithError(err).Error("could not target track")
		return
	}

	// pause
	t.mu.Lock()
	playing := t.session != nil
	if playing && !t.session.controller.Paused() {
		t.session.controller.PauseToggle()
		row := t.session.row
		t.queueDraw(func() {
			t.setTrackRowStyle(row, theme.SecondaryTextColor, trackIconPausedText)
		})
	}
	t.mu.Unlock()

	// if blank, use previous album/artist
	if editForm != nil {
		if track.Album == "" {
			track.Album = getFormInputText(editForm, "Album")
		}

		if track.Artist == "" {
			track.Artist = getFormInputText(editForm, "Artist")
		}

		editForm.Clear(true).
			AddFormItem(newInputField("Title", track.Title, t.inputDone)).
			AddFormItem(newInputField("Album", track.Album, t.inputDone)).
			AddFormItem(newInputField("Artist", track.Artist, t.inputDone)).
			AddFormItem(newDropDown("Score", Scores, indexOf(Scores, Score(track.Rating)))).
			AddButton("Save", t.save).
			AddButton("Cancel", t.editCancel)

		editForm.SetBorder(true).SetTitle("Edit Track").SetTitleAlign(tview.AlignLeft)
	}
	if pages != nil {
		pages.ShowPage("edit")
		app.SetFocus(editForm)
	}
}

// save writes the edit form's values back to the active session's track. The
// in-memory cache, session and table row are only mutated after the shelf
// confirms the write, so a failed save leaves the UI describing exactly what
// is on disk and surfaces an error message.
func (t *TrackPage) save() {
	log.Debug("saving track")
	ctx := context.Background()

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.session == nil {
		t.notify("cannot save: no track currently playing")
		return
	}

	row := t.session.row
	track := t.session.track

	if editForm == nil {
		t.notify("cannot save: edit form is not available")
		return
	}

	dd := t.dropDown("Score")
	if dd == nil {
		t.notify("could not find score field on edit form")
		return
	}
	_, score := dd.GetCurrentOption()

	titleField := inputField(editForm, "Title")
	albumField := inputField(editForm, "Album")
	artistField := inputField(editForm, "Artist")
	if titleField == nil || albumField == nil || artistField == nil {
		t.notify("could not read edit form fields")
		return
	}

	track.Title = titleField.GetText()
	track.Album = albumField.GetText()
	track.Artist = artistField.GetText()
	track.Rating = Rating(score)

	log.WithFields(log.Fields{
		"title":  track.Title,
		"album":  track.Album,
		"artist": track.Artist,
		"rating": track.Rating,
		"row":    row,
	}).Debug("collected track data from form")

	saved, err := t.shelf.SaveTrack(ctx, nil, &track)
	if err != nil {
		log.WithField("track", track).WithError(err).Error("could not save track")
		t.notify(fmt.Sprintf("could not save %q: %v — file unchanged", track.Title, err))
		return
	}

	if saved != nil {
		track = *saved
	}

	// write succeeded: the session, cache and row now all describe the same
	// persisted track
	t.session.track = track
	t.tracks[row-1] = track
	paused := t.session.controller.Paused()

	t.queueDraw(func() {
		// update track row
		t.trackCell(t.trackList, row, track)

		// restore the current play/pause visual state
		if paused {
			t.setTrackRowStyle(row, theme.SecondaryTextColor, trackIconPausedText)
		} else {
			t.setTrackRowStyle(row, theme.TertiaryTextColor, trackIconPlayingText)
		}
	})

	// switch back to tracks page
	if pages != nil {
		pages.SwitchToPage("tracks")
	}

	// unpause
	if t.session.controller.Paused() {
		t.session.controller.PauseToggle()
	}
}

func (t *TrackPage) confirmDelete(ctx context.Context, target trackTarget) {
	track, err := t.track(target)
	if err != nil {
		log.WithError(err).Error("could not target track")
		return
	}

	t.mu.Lock()
	playing := t.session != nil
	if playing && !t.session.controller.Paused() {
		t.session.controller.PauseToggle()
	}
	t.mu.Unlock()

	msg := fmt.Sprintf(`
	Delete?

	Title: %s
	Album: %s
	Artist: %s

	%s`,
		track.Title,
		track.Album,
		track.Artist,
		track.Path,
	)

	deleteModal = tview.NewModal().
		SetText(msg).
		AddButtons([]string{"Delete", "Cancel"}).
		SetDoneFunc(func(buttonIndex int, buttonLabel string) {
			if buttonLabel == "Delete" {
				err := t.deleteTrack(ctx)

				if err != nil {
					log.WithError(err).Error("could not delete track")
				}
			}
			if app != nil {
				app.SetRoot(pages, true).SetFocus(t.trackList)
			}
		})

	if app != nil {
		app.SetRoot(deleteModal, false).SetFocus(deleteModal)
	}
}

// deleteTrack removes the active session's track. The shelf delete is
// attempted first: if it fails (e.g. the file is locked or read-only) the
// playing session, cache and table are left fully intact and an error is
// surfaced. On success the controller is stopped and released, then the shelf,
// in-memory cache and table shrink together and playback continues with the
// next track. Nothing can point at the deleted item.
func (t *TrackPage) deleteTrack(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.session == nil {
		return fmt.Errorf("no track currently playing")
	}

	track := t.session.track
	row := t.session.row
	log.WithField("track", track).Debug("deleting track")

	// delete from library before touching playback: a failed delete caused by
	// permissions or a missing file must not leave the user with a stopped
	// player for a track that still exists.
	err := t.shelf.DeleteTrack(ctx, &track)
	if err != nil {
		// some platforms (notably Windows) refuse to remove a file that is
		// still open by the audio backend. Release the controller once and
		// retry; if removal still fails, leave playback fully intact.
		log.WithError(err).Debug("delete failed while track is open, retrying after stop")
		t.stopCurrentlyPlayingLocked()

		err = t.shelf.DeleteTrack(ctx, &track)
		if err != nil {
			t.notify(fmt.Sprintf("could not delete %q: %v", track.Title, err))
			// playback was released for the retry; restart the same track so
			// the session remains coherent rather than leaving silence
			if restartErr := t.cellChosenLocked(row, columnStatus); restartErr != nil {
				return restartErr
			}
			return err
		}
	} else {
		// removal succeeded: stop and release the controller so no sound or
		// file handle survives the deletion
		t.stopCurrentlyPlayingLocked()
	}

	// delete from cache: slice shrinks, indices stay aligned with table rows
	t.tracks = append(t.tracks[:row-1], t.tracks[row:]...)

	// update ui
	t.queueDraw(func() {
		t.trackList.RemoveRow(row)
	})

	log.WithFields(log.Fields{
		"track": track,
	}).Info("deleted track")

	// continue with the track that shifted into the deleted row; if the last
	// row was removed, clamp to the new last row. An empty list leaves the
	// player stopped rather than erroring.
	if len(t.tracks) == 0 {
		t.notify("last track deleted; playlist is empty")
		return nil
	}

	nextRow := row
	if nextRow > len(t.tracks) {
		nextRow = len(t.tracks)
	}

	return t.cellChosenLocked(nextRow, columnStatus)
}

// handle key input while a track is playing
func (t *TrackPage) currentlyPlayingInputCapture(event *tcell.EventKey) *tcell.EventKey {
	ctx := context.Background()

	switch event.Key() {
	case tcell.KeyESC:
		t.stopCurrentlyPlaying()
		t.welcome()
	case tcell.KeyLeft:
		t.withController(func(c player.AudioController) {
			if err := c.SeekBackward(); err != nil {
				log.WithError(err).Error("problem seeking backward")
			}
		})
	case tcell.KeyRight:
		t.withController(func(c player.AudioController) {
			if err := c.SeekForward(); err != nil {
				log.WithError(err).Error("problem seeking forward")
			}
		})
	case tcell.KeyDelete:
		t.confirmDelete(ctx, playing)
		return event
	case tcell.KeyRune:
		// attempt to use rune as string
		s := string(event.Rune())
		switch s {
		// key - playing
		// shift+key - hovered
		case "0":
			t.SetScore(Score00)
		case ")":
			t.SetScore(Score05)
		case "1":
			t.SetScore(Score10)
		case "!":
			t.SetScore(Score15)
		case "2":
			t.SetScore(Score20)
		case "@":
			t.SetScore(Score25)
		case "3":
			t.SetScore(Score30)
		case "#":
			t.SetScore(Score35)
		case "4":
			t.SetScore(Score40)
		case "$":
			t.SetScore(Score45)
		case "5":
			t.SetScore(Score50)
		case "d":
			t.describe(playing)
		case "e":
			t.edit(playing)
		case " ":
			t.pauseToggle()
		case "=":
			// IDEA: flash the label
			t.withController(player.AudioController.VolumeUp)
		case "-":
			t.withController(player.AudioController.VolumeDown)
		case "S":
			t.shuffleToggle()
		case "+":
			t.withController(player.AudioController.SpeedUp)
		case "_":
			t.withController(player.AudioController.SpeedDown)
		case "]":
			t.skip(1)
		case "[":
			t.skip(-1)
		case "?":
			log.Trace("switching to help page")
			if pages != nil {
				pages.SwitchToPage("help")
			}
		case "q":
			if app != nil {
				app.Stop()
			}
		}
	}
	return event
}

func (t *TrackPage) shuffleToggle() {
	t.mu.Lock()
	defer t.mu.Unlock()

	// thread safe? yep, under mu
	t.shuffle = !t.shuffle
	log.WithField("enabled", t.shuffle).Debug("toggling shuffle")

	if t.shuffle {
		t.statusBox.SetCell(0, 0, tview.NewTableCell(shuffleIconOn+" Shuffle: On"))
	} else {
		t.statusBox.SetCellSimple(0, 0, "")
	}
}

func (t *TrackPage) pauseToggle() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.session == nil {
		log.Debug("cannot pause, nothing currently playing")
		return
	}

	log.Debug("pausing currently playing track")
	paused := t.session.controller.PauseToggle()
	row := t.session.row

	if paused {
		t.queueDraw(func() {
			t.setTrackRowStyle(row, theme.SecondaryTextColor, trackIconPausedText)
		})
	} else {
		t.queueDraw(func() {
			t.setTrackRowStyle(row, theme.TertiaryTextColor, trackIconPlayingText)
		})
	}
}

// cellChosen is called when a user presses enter on a selected cell. It is
// also the entry point for programmatic transitions such as skipping.
func (t *TrackPage) cellChosen(row, column int) {
	t.mu.Lock()
	defer t.mu.Unlock()

	_ = t.cellChosenLocked(row, column)
}

// cellChosenLocked starts playback of the track at row. Any previously active
// session is fully stopped and its controller released before the new one is
// created, so exactly one controller is ever live and the row/controller/track
// triple always belongs to the same song.
func (t *TrackPage) cellChosenLocked(row, column int) error {
	// clear any lingering log messages.
	// TODO: maybe fire this off at an interval later
	t.logBox.Clear()

	if row == 0 {
		log.Info("please select a track")
		return nil
	}

	log.Tracef("selecting row %d column %d", row, column)

	if row > len(t.tracks) {
		log.Warnf("row out of range %d column %d, length %d", row, column, len(t.tracks))
		return nil
	}

	track := t.tracks[row-1]

	// tear down the previous session (stops sound, releases controller)
	t.stopCurrentlyPlayingLocked()

	if err := t.playTrackLocked(&track, row); err != nil {
		return err
	}

	// move the table highlight onto the row that is actually producing sound
	t.queueDraw(func() {
		t.trackList.Select(row, columnStatus)
		t.setTrackRowStyle(row, theme.TertiaryTextColor, trackIconPlayingText)
	})

	return nil
}

// setTrackRowStyle sets the style of a track row. Used for selection, pausing,
// unpausing, etc.
func (t *TrackPage) setTrackRowStyle(row int, color tcell.Color, statusColumnText string) {
	t.trackList.GetCell(row, columnStatus).SetText(statusColumnText)
	t.trackList.GetCell(row, columnArtist).SetTextColor(color)
	t.trackList.GetCell(row, columnAlbum).SetTextColor(color)
	t.trackList.GetCell(row, columnTrack).SetTextColor(color)
}

// playTrackLocked starts a fresh playback session for track. The caller must
// hold mu and is responsible for having stopped any previous session.
func (t *TrackPage) playTrackLocked(track *library.Track, row int) error {
	log.WithFields(log.Fields{
		"name": track.Title,
		"path": track.Path,
	}).Debug("playing track")

	controller, err := t.player.Play(*track, false)
	if err != nil {
		// do not take down the app over one unplayable file
		log.WithError(err).WithField("track", track).Error("could not play file")
		t.notify(fmt.Sprintf("could not play %q: %v", track.Title, err))
		return err
	}

	t.sessionID++
	t.session = &playSession{
		id:         t.sessionID,
		controller: controller,
		track:      *track,
		row:        row,
	}
	return nil
}

// audioPlaying is a loop that checks on currently playing track progress
func (t *TrackPage) audioPlaying(ctx context.Context) {
	ticker := time.NewTicker(checkAudioMillis * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Debug("context done")
			return
		case <-ticker.C:
			t.checkCurrentlyPlaying()
		}
	}
}

// stopCurrentlyPlaying tears down the active session from outside the lock.
func (t *TrackPage) stopCurrentlyPlaying() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.stopCurrentlyPlayingLocked()
}

// stopCurrentlyPlayingLocked stops and releases the active controller and
// clears the session. Caller must hold mu.
func (t *TrackPage) stopCurrentlyPlayingLocked() {
	sess := t.session
	if sess == nil {
		return
	}

	log.WithField("row", sess.row).Debug("clearing track style")
	row := sess.row

	sess.controller.Stop()
	t.session = nil

	t.queueDraw(func() {
		t.setTrackRowStyle(row, theme.PrimaryTextColor, trackIconEmptyText)
	})
}

// if audio is playing, update status, if stopped, clear
func (t *TrackPage) checkCurrentlyPlaying() {
	t.mu.Lock()

	if t.session == nil {
		t.mu.Unlock()
		return
	}

	sess := t.session
	ps, err := sess.controller.PlayState()
	if err != nil {
		t.mu.Unlock()
		log.WithError(err).Error("could not get audio play state")
		return
	}

	track := sess.track

	// natural end: latch so the auto-advance can only happen once for this
	// session. A concurrent manual skip replaces the session; the latch and
	// the lock together guarantee only one of the two transitions performs
	// the advance and only one controller remains.
	autoAdvance := false
	if ps.Finished && !sess.finishedLatch {
		sess.finishedLatch = true
		autoAdvance = true
	}

	t.mu.Unlock()

	t.updatePlayState(ps, track)

	if autoAdvance {
		log.Debug("track has finished playing")
		// move to next track
		t.skip(1)
	}
}

// skip skips forward/backward on the playlist. count can be negative to go backward.
func (t *TrackPage) skip(count int) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.skipLocked(count)
}

// skipLocked performs the skip. Caller must hold mu.
func (t *TrackPage) skipLocked(count int) {
	n := len(t.tracks)
	if n == 0 {
		// nothing to skip to: release whatever is active
		t.stopCurrentlyPlayingLocked()
		return
	}

	currentRow := 0
	if t.session != nil {
		currentRow = t.session.row
	}

	// attempt to play the next track available
	nextRow := currentRow + count

	// if shuffling, choose one at random
	if t.shuffle {
		if n == 1 {
			nextRow = 1
		} else {
			candidate := rand.Intn(n - 1)
			nextRow = candidate + 1
			// avoid re-selecting the row that is already playing
			if nextRow == currentRow {
				nextRow = n
			}
		}
	}

	// if skipping too far back, go to the end
	if nextRow <= 0 {
		nextRow = n
	}

	// if we're at the end of the list, start over
	if currentRow >= n && count > 0 {
		nextRow = 1
	}

	// never hand the table a row beyond the current (possibly post-delete)
	// list size
	if nextRow > n {
		nextRow = n
	}

	log.WithFields(log.Fields{
		"currentlyPlayingRow": currentRow,
		"nextRow":             nextRow,
		"totalTracks":         n,
		"skip":                count,
	}).Debug("skipping to next track")

	_ = t.cellChosenLocked(nextRow, columnStatus)
}

func (t *TrackPage) updatePlayState(ps player.PlayState, track library.Track) {
	percentageComplete := int(ps.Progress * 100)

	log.WithFields(log.Fields{
		"progress":   ps.Progress,
		"position":   ps.Position,
		"volume":     ps.Volume,
		"speed":      ps.Speed,
		"track":      track.Title,
		"goroutines": runtime.NumGoroutine(),
	}).Trace("play state update")

	// playStateMu is independent of mu: it only serializes this box's redraws
	// and is never held across a mu acquisition, so concurrent polls cannot
	// deadlock. The draw itself is funneled onto the tview UI thread in
	// production via queueDraw.
	t.playStateMu.Lock()
	defer t.playStateMu.Unlock()

	t.queueDraw(func() {
		t.playStateBox.SetCell(0, 0, tview.NewTableCell("Title"))
		t.playStateBox.SetCell(0, 1, &tview.TableCell{Text: track.Title, Color: theme.TertiaryTextColor})
		t.playStateBox.SetCell(1, 0, tview.NewTableCell("Album"))
		t.playStateBox.SetCell(1, 1, &tview.TableCell{Text: track.Album, Color: theme.TertiaryTextColor})
		t.playStateBox.SetCell(2, 0, tview.NewTableCell("Artist"))
		t.playStateBox.SetCell(2, 1, &tview.TableCell{Text: track.Artist, Color: theme.TertiaryTextColor})

		t.playStateBox.SetCell(0, 2, tview.NewTableCell("Progress"))
		t.playStateBox.SetCell(0, 3, &tview.TableCell{Text: fmt.Sprintf("%s %d%%", ps.Position, percentageComplete), Color: theme.TertiaryTextColor})
		t.playStateBox.SetCell(1, 2, &tview.TableCell{Text: "Volume"})
		t.playStateBox.SetCell(1, 2, tview.NewTableCell("Volume"))
		t.playStateBox.SetCell(1, 3, &tview.TableCell{Text: ps.Volume, Color: theme.TertiaryTextColor})
		t.playStateBox.SetCell(2, 2, tview.NewTableCell("Speed"))
		t.playStateBox.SetCell(2, 3, &tview.TableCell{Text: ps.Speed, Color: theme.TertiaryTextColor})
	})
}

func (t *TrackPage) welcome() {
	t.playStateBox.Clear().
		SetCell(0, 0, tview.NewTableCell("grump")).
		SetCell(0, 1, &tview.TableCell{Text: fmt.Sprintf("%s", build.Version), Color: theme.TitleColor, NotSelectable: true}).
		SetCell(1, 0, tview.NewTableCell("files scanned")).
		SetCell(1, 1, &tview.TableCell{Text: fmt.Sprintf("%d", len(t.tracks)), Color: theme.SecondaryTextColor, NotSelectable: true}).
		SetCell(2, 0, tview.NewTableCell("for help, press")).
		SetCell(2, 1, &tview.TableCell{Text: "?", Color: theme.TertiaryTextColor, NotSelectable: true})
}

// populateTrackTable fills the table with the header row and one row per
// cached track. It is idempotent: it clears first so repeated calls (e.g.
// headless test setup after Page()) cannot duplicate rows.
func (t *TrackPage) populateTrackTable() {
	t.trackList.Clear()
	t.trackColumns(t.trackList)

	for i, track := range t.tracks {
		// incr by one to pass table headers
		t.trackCell(t.trackList, i+1, track)
	}
}

func (t *TrackPage) trackColumns(table *tview.Table) {
	table.
		SetCell(0, columnStatus, &tview.TableCell{Text: trackIconEmptyText, Color: theme.TitleColor, NotSelectable: true}).
		SetCell(0, columnArtist, &tview.TableCell{Text: "Artist", Color: theme.TitleColor, NotSelectable: true}).
		SetCell(0, columnAlbum, &tview.TableCell{Text: "Album", Color: theme.TitleColor, NotSelectable: true}).
		SetCell(0, columnTrack, &tview.TableCell{Text: "Title", Color: theme.TitleColor, NotSelectable: true}).
		SetCell(0, columnRating, &tview.TableCell{Text: "Rating", Color: theme.TitleColor, NotSelectable: true})
}

// SetScore writes a new rating for the currently playing track. The shelf is
// the source of truth: if SaveTrack fails (e.g. the file is not writable) the
// session, cache and table keep showing the previous rating and an error is
// surfaced, so the UI can never silently disagree with disk.
func (t *TrackPage) SetScore(score string) {
	ctx := context.Background()
	log.WithFields(log.Fields{"score": score}).Debug("setting score")

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.session == nil {
		t.notify("cannot set rating: no track currently playing")
		return
	}

	row := t.session.row
	updated := t.session.track
	previousRating := updated.Rating
	updated.Rating = Rating(score)

	_, err := t.shelf.SaveTrack(ctx, nil, &updated)
	if err != nil {
		log.WithError(err).WithField("rating", updated.Rating).Error("could not set rating on track")
		t.notify(fmt.Sprintf("could not save rating for %q: %v — rating kept at %s",
			updated.Title, err, Score(previousRating)))
		return
	}

	// write succeeded: bind the new rating to the same session, cache entry
	// and table row that are producing sound
	t.session.track = updated
	t.tracks[row-1] = updated

	// update track row and restore the "playing" visual state
	t.queueDraw(func() {
		t.trackCell(t.trackList, row, updated)
		t.setTrackRowStyle(row, theme.TertiaryTextColor, trackIconPlayingText)
	})
}

func (t *TrackPage) trackCell(table *tview.Table, row int, track library.Track) {
	title := track.Title

	// use path if title is empty
	if track.Title == "" {
		title = track.Path
	}

	scoreText := Score(track.Rating)
	scoreColor := ScoreColor(scoreText)

	table.
		SetCell(row, columnStatus, &tview.TableCell{Text: trackIconEmptyText, Color: theme.PrimaryTextColor}).
		SetCell(row, columnArtist, &tview.TableCell{Text: track.Artist, Color: theme.PrimaryTextColor, Expansion: 4, MaxWidth: 8}).
		SetCell(row, columnAlbum, &tview.TableCell{Text: track.Album, Color: theme.PrimaryTextColor, Expansion: 4, MaxWidth: 8}).
		SetCell(row, columnTrack, &tview.TableCell{Text: title, Color: theme.PrimaryTextColor, Expansion: 10, MaxWidth: 8}).
		SetCell(row, columnRating, &tview.TableCell{Text: scoreText, Color: scoreColor})
}

// notify surfaces a user-visible status message in the log box and the logs.
func (t *TrackPage) notify(message string) {
	log.Info(message)
	if t.logBox != nil {
		t.logBox.SetText(message)
	}
}

// queueUpdateDraw runs f on the tview UI thread when an application is running,
// and inline otherwise (headless tests). Inline execution keeps table state
// deterministic for tests; queued execution keeps all tview mutation on the
// single UI thread in production. Callers that need their own draw
// serialization (e.g. the progress poller) must guard it with a dedicated lock
// that is never nested with mu.
func (t *TrackPage) queueDraw(f func()) {
	if app == nil {
		f()
		return
	}
	app.QueueUpdateDraw(f)
}

// currentSession returns a copy of the active session for assertions outside
// the playback lock. The boolean is false when nothing is playing.
func (t *TrackPage) currentSession() (playSession, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.session == nil {
		return playSession{}, false
	}
	return *t.session, true
}
