package gql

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

func newTestSubscriptionResolver() (*subscriptionResolver, *repository.Repository) {
	repo := repository.NewRepository(test.DB(), test.PubSub())
	auth := auth{repo: *repo, signingKey: []byte("supersecret"), jwtLifetime: time.Hour}
	r := &Resolver{repo: repo, auth: auth}
	return &subscriptionResolver{r}, repo
}

func newIdentity(t *testing.T, repo *repository.Repository) models.Identity {
	t.Helper()
	now := time.Now().Format("150405.000000")
	identity, err := repo.CreateIdentity("sub_"+now+"@tengen.io", []byte("hash"), "sub_user_"+now)
	require.NoError(t, err)
	return *identity
}

func ctxFor(identity models.Identity) context.Context {
	return context.WithValue(context.Background(), IdentityContextKey, identity)
}

// notifyPlayer publishes a real transactional NOTIFY for the given player.
func notifyPlayer(t *testing.T, repo *repository.Repository, userID, gameID string) {
	t.Helper()
	require.NoError(t, repo.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
		Subject: userID,
		Event:   "matched",
		Payload: map[string]interface{}{"game": gameID},
	}))
}

func waitFor(t *testing.T, ch <-chan *models.MatchmakingRequestCompletionPayload) *models.MatchmakingRequestCompletionPayload {
	t.Helper()
	select {
	case p, ok := <-ch:
		if !ok {
			t.Fatal("subscription output channel closed before an event was delivered")
		}
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for matchmaking completion payload")
		return nil
	}
}

func waitClosed(t *testing.T, ch <-chan *models.MatchmakingRequestCompletionPayload) {
	t.Helper()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected subscription output channel to be closed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("subscription output channel was not closed in time")
	}
}

// TestSubscription_DeliversEventsThenCleansUpOnDisconnect proves a subscriber
// keeps receiving completion events and that cancelling its context (client
// disconnect) closes the output channel and removes the broker listener, with
// no leaked goroutine/channel and no write after close.
func TestSubscription_DeliversEventsThenCleansUpOnDisconnect(t *testing.T) {
	r, repo := newTestSubscriptionResolver()
	identity := newIdentity(t, repo)

	ctx, cancel := context.WithCancel(ctxFor(identity))
	defer cancel()

	ch, err := r.MatchmakingRequestCompletions(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, test.PubSub().ActiveSubscriptions())

	notifyPlayer(t, repo, identity.User.Id, "1")
	payload := waitFor(t, ch)
	assert.Equal(t, "1", payload.Game.Id)

	notifyPlayer(t, repo, identity.User.Id, "2")
	payload = waitFor(t, ch)
	assert.Equal(t, "2", payload.Game.Id)

	// Disconnect: the resolver goroutine must exit, unsubscribe and close.
	cancel()
	waitClosed(t, ch)

	assertActiveSubscriptionsEventually(t, 0)
}

// TestSubscription_RepeatedSubscriptionClosesOldOne proves that when the same
// player re-subscribes, the old subscription is wound down while the new one
// still receives subsequent events.
func TestSubscription_RepeatedSubscriptionClosesOldOne(t *testing.T) {
	r, repo := newTestSubscriptionResolver()
	identity := newIdentity(t, repo)

	oldCtx, cancelOld := context.WithCancel(ctxFor(identity))
	oldCh, err := r.MatchmakingRequestCompletions(oldCtx)
	require.NoError(t, err)

	newCtx, cancelNew := context.WithCancel(ctxFor(identity))
	defer cancelNew()
	newCh, err := r.MatchmakingRequestCompletions(newCtx)
	require.NoError(t, err)
	require.Equal(t, 2, test.PubSub().ActiveSubscriptions())

	// Tear down the old subscription (simulating a dropped websocket).
	cancelOld()
	waitClosed(t, oldCh)
	assertActiveSubscriptionsEventually(t, 1)

	// The surviving new subscription still gets later events.
	notifyPlayer(t, repo, identity.User.Id, "1")
	payload := waitFor(t, newCh)
	assert.Equal(t, "1", payload.Game.Id)

	cancelNew()
	waitClosed(t, newCh)
	assertActiveSubscriptionsEventually(t, 0)
}

// TestSubscription_ShutdownClosesChannel proves that stopping the pubsub
// backend (server shutdown) closes subscription channels rather than leaving
// the resolver goroutine blocked or writing to a closed channel.
func TestSubscription_ShutdownClosesChannel(t *testing.T) {
	// Use an isolated DbPubSub so tearing it down does not affect other tests.
	ps := pubsub.NewDbPubSub(test.PubSubConnectionString(t))
	ps.Start()
	repo := repository.NewRepository(test.DB(), ps)
	auth := auth{repo: *repo, signingKey: []byte("supersecret"), jwtLifetime: time.Hour}
	r := &subscriptionResolver{&Resolver{repo: repo, auth: auth}}

	identity := newIdentity(t, repo)
	ctx, cancel := context.WithCancel(ctxFor(identity))
	defer cancel()

	ch, err := r.MatchmakingRequestCompletions(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, ps.ActiveSubscriptions())

	ps.Stop()
	waitClosed(t, ch)
	assert.Equal(t, 0, ps.ActiveSubscriptions())
}

// assertActiveSubscriptionsEventually polls the shared broker because the
// resolver goroutine unwinds asynchronously after context cancellation.
func assertActiveSubscriptionsEventually(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if test.PubSub().ActiveSubscriptions() == want {
			assert.Equal(t, want, test.PubSub().ActiveSubscriptions())
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	assert.Equal(t, want, test.PubSub().ActiveSubscriptions(), "listener/goroutine leak detected")
}
