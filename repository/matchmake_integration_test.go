package repository

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/test"
)

// uniqueEmail gives each test run distinct fixture data because the test
// database is migrated once per package and reused across tests.
func uniqueEmail(prefix string) string {
	return prefix + "_" + time.Now().Format("20060102T150405.000000") + "@tengen.io"
}

func createUserWithRequest(t *testing.T, r *Repository, name string) (*models.MatchmakingRequest, *models.Identity) {
	t.Helper()
	identity, err := r.CreateIdentity(uniqueEmail(name), []byte("hash"), name+"_user")
	require.NoError(t, err)
	cleanupIdentity(t, r, identity)

	req, err := r.CreateMatchmakingRequest(identity.User, 100)
	require.NoError(t, err)
	return req, identity
}

// cleanupIdentity deletes every row tied to a test-created identity so the
// shared, once-migrated test database is left indistinguishable from its
// fixture state. Ordering respects foreign keys; matchmaking requests are
// deleted first (they reference users), then game edges, games and users.
func cleanupIdentity(t *testing.T, r *Repository, identity *models.Identity) {
	t.Helper()
	t.Cleanup(func() {
		handle := test.DB()
		userID := identity.User.Id
		handle.MustExec("DELETE FROM matchmake_requests WHERE user_id = $1", userID)
		handle.MustExec("DELETE FROM game_user WHERE user_id = $1", userID)
		// Remove games that now have no players and were created by the tests.
		handle.MustExec("DELETE FROM games WHERE id NOT IN (SELECT DISTINCT game_id FROM game_user) AND id > 2")
		handle.MustExec("DELETE FROM users WHERE identity_id = $1", identity.Id)
		handle.MustExec("DELETE FROM identities WHERE id = $1", identity.Id)
	})
}

// TestMatchRequests_AtomicHappyPath proves a successful match creates a game,
// removes BOTH queue records, and publishes one notification per player — all
// committed together against the real database.
func TestMatchRequests_AtomicHappyPath(t *testing.T) {
	r := NewRepository(test.DB(), test.PubSub())

	reqA, idA := createUserWithRequest(t, r, "mm_happy_a")
	reqB, idB := createUserWithRequest(t, r, "mm_happy_b")

	topicA := pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, idA.User.Id)
	topicB := pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, idB.User.Id)

	subA, unsubA := test.PubSub().Subscribe(topicA)
	defer unsubA()
	subB, unsubB := test.PubSub().Subscribe(topicB)
	defer unsubB()

	gameId, err := r.MatchRequests(*reqA, *reqB)
	require.NoError(t, err)
	assert.NotEmpty(t, gameId)

	// Both queue records are gone.
	remaining, err := r.GetMatchmakingRequests()
	require.NoError(t, err)
	for _, req := range remaining {
		assert.NotEqual(t, reqA.Id, req.Id, "request A should have been deleted")
		assert.NotEqual(t, reqB.Id, req.Id, "request B should have been deleted")
	}

	// The game exists and both players are attached.
	game, err := r.GetGameById(gameId)
	require.NoError(t, err)
	assert.Equal(t, models.GameStateNegotiation, game.State)

	edges, err := r.GetUsersForGame(gameId)
	require.NoError(t, err)
	assert.Len(t, edges, 2)

	// Each player receives exactly one "matched" notification referencing the
	// new game, delivered over the real Postgres NOTIFY channel.
	expectEvent := func(ch <-chan pubsub.Event, subject string) {
		select {
		case ev := <-ch:
			assert.Equal(t, subject, ev.Subject)
			assert.Equal(t, "matched", ev.Event)
			assert.Equal(t, gameId, ev.Payload["game"])
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for matchmaking event for %s", subject)
		}
	}
	expectEvent(subA, idA.User.Id)
	expectEvent(subB, idB.User.Id)
}

// TestMatchRequests_RollbackLeavesNoHalfState forces a failure inside the
// match transaction and proves nothing is partially applied: no game is left
// behind and BOTH queue records remain available for a later round. This is
// the "no game without notification / no notification without game" guarantee.
func TestMatchRequests_RollbackLeavesNoHalfState(t *testing.T) {
	r := NewRepository(test.DB(), test.PubSub())

	reqA, _ := createUserWithRequest(t, r, "mm_rollback_a")
	// A request whose id does not exist, so locking cannot find two rows.
	ghost := *reqA
	ghost.Id = "999999999"

	gamesBefore := countGames(t, r)

	_, err := r.MatchRequests(*reqA, ghost)
	require.Equal(t, ErrMatchAlreadyConsumed, err)

	// No new game was created.
	assert.Equal(t, gamesBefore, countGames(t, r), "no game should survive a rolled-back match")

	// The still-valid request remains queued and can be retried.
	remaining, err := r.GetMatchmakingRequests()
	require.NoError(t, err)
	found := false
	for _, req := range remaining {
		if req.Id == reqA.Id {
			found = true
		}
	}
	assert.True(t, found, "request A must remain queued after a failed match for retry")
}

// TestMatchRequests_NoDoubleConsumption proves a queue record can be consumed
// at most once: after a successful match deletes the rows, a second attempt
// pairing one of the same records is rejected rather than creating another game.
func TestMatchRequests_NoDoubleConsumption(t *testing.T) {
	r := NewRepository(test.DB(), test.PubSub())

	reqA, _ := createUserWithRequest(t, r, "mm_double_a")
	reqB, _ := createUserWithRequest(t, r, "mm_double_b")
	reqC, _ := createUserWithRequest(t, r, "mm_double_c")

	gamesBefore := countGames(t, r)

	_, err := r.MatchRequests(*reqA, *reqB)
	require.NoError(t, err)
	assert.Equal(t, gamesBefore+1, countGames(t, r))

	// Reusing A (already consumed) with a fresh C must be rejected and must
	// not create a game or swallow C.
	_, err = r.MatchRequests(*reqA, *reqC)
	require.Equal(t, ErrMatchAlreadyConsumed, err)
	assert.Equal(t, gamesBefore+1, countGames(t, r), "second attempt must not create a game")

	// C is still queued and pairable in a later round.
	remaining, err := r.GetMatchmakingRequests()
	require.NoError(t, err)
	cStillQueued := false
	for _, req := range remaining {
		if req.Id == reqC.Id {
			cStillQueued = true
		}
	}
	assert.True(t, cStillQueued, "unconsumed request C must remain queued")
}

// TestWithTx_RollsBackOnError directly verifies the transaction wrapper undoes
// all writes when the callback fails (the original bug ran statements outside
// the tx and never rolled back).
func TestWithTx_RollsBackOnError(t *testing.T) {
	r := NewRepository(test.DB(), test.PubSub())

	gamesBefore := countGames(t, r)
	boom := assertError("boom")

	err := r.WithTx(func(tx *Repository) error {
		users := []models.User{{NodeFields: models.NodeFields{Id: "1"}}}
		if _, gerr := tx.CreateGame(models.GameTypeStandard, 9, models.GameStateNegotiation, users); gerr != nil {
			return gerr
		}
		return boom
	})
	require.Equal(t, boom, err)
	assert.Equal(t, gamesBefore, countGames(t, r), "game created in a failed transaction must be rolled back")
}

// TestPublish_OnlyDeliversOnCommit proves pg_notify is transactional: an
// event published in a rolled-back tx is never delivered, while a committed
// one is.
func TestPublish_OnlyDeliversOnCommit(t *testing.T) {
	r := NewRepository(test.DB(), test.PubSub())
	ps := test.PubSub()
	subject := "notify_rollback_subject"
	topic := pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, subject)
	ch, unsub := ps.Subscribe(topic)
	defer unsub()

	rollbackErr := assertError("rollback publish")
	err := r.WithTx(func(tx *Repository) error {
		if perr := tx.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
			Subject: subject, Event: "matched", Payload: map[string]interface{}{"game": "rolled-back"},
		}); perr != nil {
			return perr
		}
		return rollbackErr
	})
	require.Equal(t, rollbackErr, err)

	// A committed event must arrive; if the rolled-back event leaked it would
	// show up first and this assertion would fail.
	require.NoError(t, r.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
		Subject: subject, Event: "matched", Payload: map[string]interface{}{"game": "committed"},
	}))
	select {
	case ev := <-ch:
		assert.Equal(t, "committed", ev.Payload["game"], "only the committed notification must be delivered")
	case <-time.After(5 * time.Second):
		t.Fatal("did not receive committed event")
	}

	// Give a leaked rolled-back notification a chance to arrive and fail the test.
	select {
	case ev := <-ch:
		t.Fatalf("rolled-back notification leaked: %+v", ev)
	case <-time.After(500 * time.Millisecond):
		// expected: nothing else arrives
	}
}

func countGames(t *testing.T, r *Repository) int {
	t.Helper()
	games, err := r.GetGamesByState(
		[]models.GameState{models.GameStateNegotiation, models.GameStateInProgress, models.GameStateFinished},
	)
	require.NoError(t, err)
	return len(games)
}

type sentinelErr string

func (e sentinelErr) Error() string { return string(e) }

func assertError(msg string) error { return sentinelErr(msg) }
