package matchmake

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/repository"
	"github.com/tengen-io/server/test"
)

func TestMain(m *testing.M) {
	test.TestMain(m, "matchmake")
}

// newTestDbPool builds a DbPool against the shared migrated test database.
func newTestDbPool(t *testing.T) (DbPool, *repository.Repository) {
	t.Helper()
	repo := repository.NewRepository(test.DB(), test.PubSub())
	return DbPool{repo: repo}, repo
}

func mmUser(t *testing.T, repo *repository.Repository, name string) models.User {
	t.Helper()
	identity, err := repo.CreateIdentity(
		"mm_e2e_"+name+"_"+time.Now().Format("150405.000000")+"@tengen.io",
		[]byte("hash"), name)
	require.NoError(t, err)
	return identity.User
}

// TestMatchmaker_EndToEnd_DbPool drives the real production path: requests are
// read from Postgres, the matchmaker plans disjoint pairs, and DbPool.match
// atomically creates the game, clears both queue records and notifies both
// players over the real NOTIFY channel.
func TestMatchmaker_EndToEnd_DbPool(t *testing.T) {
	pool, repo := newTestDbPool(t)

	userA := mmUser(t, repo, "a")
	userB := mmUser(t, repo, "b")

	reqA, err := repo.CreateMatchmakingRequest(userA, 100)
	require.NoError(t, err)
	reqB, err := repo.CreateMatchmakingRequest(userB, 100)
	require.NoError(t, err)

	topicA := pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, userA.Id)
	topicB := pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, userB.Id)
	chA, offA := test.PubSub().Subscribe(topicA)
	defer offA()
	chB, offB := test.PubSub().Subscribe(topicB)
	defer offB()

	m := newMatchmaker(pool, time.Second)
	matches, err := m.tick()
	require.NoError(t, err)
	require.NotEmpty(t, matches, "the two compatible requests should form a pair")

	// Exercise the production match path (atomic transaction + notifications).
	require.NoError(t, pool.match(matches[0].i, matches[0].j))

	// Both queue records are removed.
	remaining, err := repo.GetMatchmakingRequests()
	require.NoError(t, err)
	for _, req := range remaining {
		assert.NotEqual(t, reqA.Id, req.Id)
		assert.NotEqual(t, reqB.Id, req.Id)
	}

	// Both players are notified, each referencing the same newly created game.
	var gameIdA, gameIdB string
	select {
	case ev := <-chA:
		gameIdA, _ = ev.Payload["game"].(string)
		assert.Equal(t, userA.Id, ev.Subject)
	case <-time.After(5 * time.Second):
		t.Fatal("player A did not receive completion event")
	}
	select {
	case ev := <-chB:
		gameIdB, _ = ev.Payload["game"].(string)
		assert.Equal(t, userB.Id, ev.Subject)
	case <-time.After(5 * time.Second):
		t.Fatal("player B did not receive completion event")
	}
	assert.NotEmpty(t, gameIdA)
	assert.Equal(t, gameIdA, gameIdB, "both notifications must reference the same game")

	// The game exists with two players.
	edges, err := repo.GetUsersForGame(gameIdA)
	require.NoError(t, err)
	assert.Len(t, edges, 2)
}

// TestMatchmaker_FailedMatchIsRetriedNotStuck proves a failed pairing (here a
// stale candidate whose record is gone) does not permanently consume or wedge
// the still-valid request: it stays in the queue for a later round.
func TestMatchmaker_FailedMatchIsRetriedNotStuck(t *testing.T) {
	pool, repo := newTestDbPool(t)

	userA := mmUser(t, repo, "retry")
	reqA, err := repo.CreateMatchmakingRequest(userA, 100)
	require.NoError(t, err)

	stale := *reqA
	stale.Id = "999999999"

	// Simulate a round that selected a pair whose other side was consumed.
	err = pool.match(*reqA, stale)
	require.Equal(t, repository.ErrMatchAlreadyConsumed, err)

	// reqA remains queued and visible to the next round.
	requests, err := repo.GetMatchmakingRequests()
	require.NoError(t, err)
	found := false
	for _, req := range requests {
		if req.Id == reqA.Id {
			found = true
		}
	}
	assert.True(t, found, "valid request must remain queued after a failed match")
}

// TestMatchmaker_ConcurrentMatchesConsumeEachRecordOnce runs two simultaneous
// matches sharing one request. The FOR UPDATE lock must guarantee exactly one
// succeeds: the loser gets ErrMatchAlreadyConsumed, only one game is created,
// and the shared record is never paired twice.
func TestMatchmaker_ConcurrentMatchesConsumeEachRecordOnce(t *testing.T) {
	pool, repo := newTestDbPool(t)

	userA := mmUser(t, repo, "conc_a")
	userB := mmUser(t, repo, "conc_b")
	userC := mmUser(t, repo, "conc_c")

	reqA, err := repo.CreateMatchmakingRequest(userA, 100)
	require.NoError(t, err)
	reqB, err := repo.CreateMatchmakingRequest(userB, 100)
	require.NoError(t, err)
	reqC, err := repo.CreateMatchmakingRequest(userC, 100)
	require.NoError(t, err)

	gamesBefore := countAllGames(t, repo)

	type result struct{ err error }
	resCh := make(chan result, 2)
	go func() { resCh <- result{pool.match(*reqA, *reqB)} }()
	go func() { resCh <- result{pool.match(*reqA, *reqC)} }()

	var successes, consumed int
	for i := 0; i < 2; i++ {
		res := <-resCh
		switch {
		case res.err == nil:
			successes++
		case res.err == repository.ErrMatchAlreadyConsumed:
			consumed++
		default:
			require.NoError(t, res.err)
		}
	}

	assert.Equal(t, 1, successes, "exactly one concurrent match must succeed")
	assert.Equal(t, 1, consumed, "the losing match must be rejected as already consumed")
	assert.Equal(t, gamesBefore+1, countAllGames(t, repo), "only one game may be created")

	// The shared request A is gone; exactly one of B/C was consumed, leaving
	// the other still queued for a future round.
	remaining, err := repo.GetMatchmakingRequests()
	require.NoError(t, err)
	for _, req := range remaining {
		assert.NotEqual(t, reqA.Id, req.Id, "shared request must be consumed")
	}
}

func countAllGames(t *testing.T, repo *repository.Repository) int {
	t.Helper()
	games, err := repo.GetGamesByState(
		[]models.GameState{models.GameStateNegotiation, models.GameStateInProgress, models.GameStateFinished},
	)
	require.NoError(t, err)
	return len(games)
}

// TestMatchmaker_RunStopsOnContextCancel proves the run loop goroutine exits
// when its context is cancelled instead of running forever.
func TestMatchmaker_RunStopsOnContextCancel(t *testing.T) {
	pool, _ := newTestDbPool(t)
	m := newMatchmaker(pool, 50*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.run(ctx)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("matchmaker run loop did not stop after context cancellation")
	}
}
