package matchmake

import (
	"context"
	"log"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"syscall"
	"time"

	"github.com/tengen-io/server/db"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/repository"
)

type pool interface {
	requests() ([]models.MatchmakingRequest, error)
	match(models.MatchmakingRequest, models.MatchmakingRequest) error
}

type DbPool struct {
	repo *repository.Repository
}

func (p DbPool) requests() ([]models.MatchmakingRequest, error) {
	return p.repo.GetMatchmakingRequests()
}

// match delegates to the repository's atomic pairing. The game is created,
// both queue records removed and both notifications enqueued inside a single
// transaction; a failure rolls everything back, leaving no half state. A
// candidate that another round already consumed is reported as
// ErrMatchAlreadyConsumed and simply skipped by the run loop.
func (p DbPool) match(i models.MatchmakingRequest, j models.MatchmakingRequest) error {
	_, err := p.repo.MatchRequests(i, j)
	return err
}

type match struct {
	i models.MatchmakingRequest
	j models.MatchmakingRequest
}

type matchmaker struct {
	pool         pool
	tickInterval time.Duration
}

func newMatchmaker(pool pool, tick time.Duration) *matchmaker {
	return &matchmaker{
		pool:         pool,
		tickInterval: tick,
	}
}

// run executes matchmaking rounds until ctx is cancelled. Each round reads the
// current queue, computes a set of disjoint pairs (every request appears in at
// most one pair), then attempts them one by one. A failed pair is logged and
// skipped: its records remain untouched (a rolled-back transaction leaves them
// in place), so they are retried on a later round rather than being dropped or
// consumed twice.
func (m *matchmaker) run(ctx context.Context) {
	ticker := time.NewTicker(m.tickInterval)
	defer ticker.Stop()

	for {
		m.tickOnce(ctx)

		select {
		case <-ctx.Done():
			log.Println("matchmaker: shutdown requested, stopping")
			return
		case <-ticker.C:
		}
	}
}

func (m *matchmaker) tickOnce(ctx context.Context) {
	log.Println("starting matchmaking run...")
	start := time.Now()

	matches, err := m.tick()
	if err != nil {
		log.Printf("error in matchmaking run: %s", err)
		return
	}
	log.Printf("matchmaking done. pairs planned: %d", len(matches))

	for _, pair := range matches {
		// Stop dispatching if shutdown was signalled mid-round.
		select {
		case <-ctx.Done():
			return
		default:
		}

		if err := m.pool.match(pair.i, pair.j); err != nil {
			if err == repository.ErrMatchAlreadyConsumed {
				log.Printf("skipping pair (%s,%s): request already consumed by another round", pair.i.Id, pair.j.Id)
			} else {
				log.Printf("match failed for pair (%s,%s), will retry next round: %s", pair.i.Id, pair.j.Id, err)
			}
			continue
		}
		log.Printf("matched: %+v, %+v", pair.i, pair.j)
	}

	log.Printf("elapsed: %dms", time.Since(start)/time.Millisecond)
}

// tick computes disjoint pairs from the current requests. A request already
// used in a pair is tracked by its primary key in the consumed set, so the same
// record can never be selected twice within a round even if two requests were
// otherwise structurally equal.
func (m *matchmaker) tick() ([]match, error) {
	requests, err := m.pool.requests()
	if err != nil {
		return nil, err
	}

	consumed := make(map[string]bool, len(requests))
	matches := make([]match, 0)

	for i := 0; i < len(requests); i++ {
		r1 := requests[i]
		if consumed[r1.Id] {
			continue
		}

		pairs := make([]models.MatchmakingRequest, 0)

		for j := 0; j < len(requests); j++ {
			r2 := requests[j]
			if i == j || consumed[r2.Id] || r1.User.Id == r2.User.Id {
				continue
			}

			delta := abs(r1.Rank - r2.Rank)
			if delta < r1.Delta && delta < r2.Delta {
				pairs = append(pairs, r2)
			}
		}

		if len(pairs) == 0 {
			continue
		}

		sort.Slice(pairs, func(a, b int) bool {
			return abs(r1.Rank-pairs[a].Rank) < abs(r1.Rank-pairs[b].Rank)
		})

		partner := pairs[0]
		consumed[r1.Id] = true
		consumed[partner.Id] = true
		matches = append(matches, match{r1, partner})
	}

	return matches, nil
}

// Start wires the real Postgres-backed pool and runs the matchmaker until the
// process is interrupted, at which point it returns rather than leaking the
// loop goroutine.
func Start() {
	repo := makeRepo()
	pool := DbPool{repo: repo}

	tickTimeStr := os.Getenv("TENGEN_MATCHMAKE_TICK_TIME_MS")
	tickTimeMs, err := strconv.Atoi(tickTimeStr)
	if err != nil {
		log.Fatalf("Could not parse TENGEN_MATCHMAKE_TICK_TIME_MS")
	}
	tickTime := time.Duration(tickTimeMs) * time.Millisecond

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("starting matchmaker")
	newMatchmaker(pool, tickTime).run(ctx)
}

func abs(n int) int {
	if n < 0 {
		return -1 * n
	}
	return n
}

func makeRepo() *repository.Repository {
	port, err := strconv.Atoi(os.Getenv("TENGEN_DB_PORT"))
	if err != nil {
		log.Fatal("Could not parse TENGEN_DB_PORT")
	}

	config := db.PostgresDBConfig{
		Host:     os.Getenv("TENGEN_DB_HOST"),
		Port:     port,
		User:     os.Getenv("TENGEN_DB_USER"),
		Database: os.Getenv("TENGEN_DB_DATABASE"),
		Password: os.Getenv("TENGEN_DB_PASSWORD"),
	}

	sqlxDB, err := db.NewPostgresDb(config)
	if err != nil {
		log.Fatal("Unable to connect to DB.", err)
	}

	// The matchmaker only publishes NOTIFY; it never subscribes, so the pubsub
	// listener is not started here.
	ps := pubsub.NewDbPubSub(config.Url())

	return repository.NewRepository(sqlxDB, ps)
}
