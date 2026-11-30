package repository

import (
	"errors"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"strconv"
	"time"
)

// ErrMatchAlreadyConsumed is returned when a matchmaking request can no longer
// be paired because another round already consumed (deleted) it. The caller
// skips the candidate instead of treating it as a hard failure, so a stale
// candidate never blocks the queue and is never paired twice.
var ErrMatchAlreadyConsumed = errors.New("matchmaking request already consumed")

func (r *Repository) GetMatchmakingRequests() ([]models.MatchmakingRequest, error) {
	rows, err := r.conn().Query("SELECT id, user_id, rank, rank_delta, created_at, updated_at FROM matchmake_requests")
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	requests := make([]models.MatchmakingRequest, 0)
	for rows.Next() {
		var request models.MatchmakingRequest
		err := rows.Scan(&request.Id, &request.User.Id, &request.Rank, &request.Delta, &request.CreatedAt, &request.UpdatedAt)
		if err != nil {
			return nil, err
		}

		requests = append(requests, request)
	}

	return requests, nil
}

func (r *Repository) GetMatchmakingRequestsForUser(user models.User) ([]models.MatchmakingRequest, error) {
	rows, err := r.conn().Query("SELECT id, user_id, rank, rank_delta, created_at, updated_at FROM matchmake_requests WHERE user_id = $1", user.Id)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	requests := make([]models.MatchmakingRequest, 0)
	for rows.Next() {
		var request models.MatchmakingRequest
		err := rows.Scan(&request.Id, &request.User.Id, &request.Rank, &request.Delta, &request.CreatedAt, &request.UpdatedAt)
		if err != nil {
			return nil, err
		}

		requests = append(requests, request)
	}

	return requests, nil
}

func (r *Repository) CreateMatchmakingRequest(user models.User, delta int) (*models.MatchmakingRequest, error) {
	now := time.Now().UTC()
	ts := pq.FormatTimestamp(now)

	// TODO(eac): add real ranks and queues
	row := r.conn().QueryRowx("INSERT INTO matchmake_requests (queue, user_id, rank, rank_delta, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6) RETURNING id", "FIXME", user.Id, 10, delta, ts, ts)
	var id int64
	err := row.Scan(&id)
	if err != nil {
		return nil, err
	}

	return &models.MatchmakingRequest{
		NodeFields: models.NodeFields{
			Id:        strconv.FormatInt(id, 10),
			CreatedAt: now,
		},
		User:  user,
		Delta: delta,
		Rank:  10,
		Queue: "FIXME",
	}, nil

}

func (r *Repository) DeleteMatchmakingRequest(request models.MatchmakingRequest) error {
	_, err := r.conn().Exec("DELETE FROM matchmake_requests WHERE id = $1", request.Id)
	return err
}

// lockMatchmakingRequests locks the rows for the given requests with
// SELECT ... FOR UPDATE so concurrent matchmaking rounds block until the
// owning transaction finishes. Re-locking inside the writing transaction is
// what prevents two rounds from pairing the same record: the first round to
// commit deletes the rows, so the second round's subsequent delete matches
// nothing and the match is aborted.
func (r *Repository) lockMatchmakingRequests(ids []string) ([]models.MatchmakingRequest, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	query, args, err := buildInQuery(
		"SELECT id, user_id, rank, rank_delta, created_at, updated_at FROM matchmake_requests WHERE id IN (?) ORDER BY id FOR UPDATE",
		ids,
	)
	if err != nil {
		return nil, err
	}

	c := r.conn()
	rows, err := c.Query(c.Rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	locked := make([]models.MatchmakingRequest, 0, len(ids))
	for rows.Next() {
		var req models.MatchmakingRequest
		if err := rows.Scan(&req.Id, &req.User.Id, &req.Rank, &req.Delta, &req.CreatedAt, &req.UpdatedAt); err != nil {
			return nil, err
		}
		locked = append(locked, req)
	}

	return locked, rows.Err()
}

// deleteMatchmakingRequestOnce deletes the request and reports whether a row
// was actually removed. A false result means another round consumed it first.
func (r *Repository) deleteMatchmakingRequestOnce(id string) (bool, error) {
	res, err := r.conn().Exec("DELETE FROM matchmake_requests WHERE id = $1", id)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}

	return n == 1, nil
}

// MatchRequests performs a single, atomic matchmaking round for one pair.
// Within one transaction it:
//  1. locks both candidate rows (FOR UPDATE) and confirms they still exist,
//  2. creates the game and its player edges,
//  3. deletes both queue records, aborting if either was already consumed,
//  4. enqueues one "matched" notification per player via pg_notify.
//
// Because the NOTIFY calls run on the same transaction, the notifications are
// delivered if and only if the game creation and deletes commit. Any failure
// rolls everything back, so there is never a game without notifications or a
// notification without a game. Returns ErrMatchAlreadyConsumed if either
// candidate vanished before the lock.
func (r *Repository) MatchRequests(a, b models.MatchmakingRequest) (string, error) {
	gameId := ""

	err := r.WithTx(func(tx *Repository) error {
		locked, err := tx.lockMatchmakingRequests([]string{a.Id, b.Id})
		if err != nil {
			return err
		}
		if len(locked) != 2 {
			return ErrMatchAlreadyConsumed
		}

		users := []models.User{
			{NodeFields: models.NodeFields{Id: a.User.Id}},
			{NodeFields: models.NodeFields{Id: b.User.Id}},
		}

		game, err := tx.CreateGame(models.GameTypeStandard, 19, models.GameStateNegotiation, users)
		if err != nil {
			return err
		}
		gameId = game.Id

		for _, id := range []string{a.Id, b.Id} {
			deleted, err := tx.deleteMatchmakingRequestOnce(id)
			if err != nil {
				return err
			}
			if !deleted {
				// Row disappeared between the lock and the delete. Rolling
				// back also undoes the game, keeping state consistent.
				return ErrMatchAlreadyConsumed
			}
		}

		payload := map[string]interface{}{"game": game.Id}
		if err := tx.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{Subject: a.User.Id, Event: "matched", Payload: payload}); err != nil {
			return err
		}
		if err := tx.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{Subject: b.User.Id, Event: "matched", Payload: payload}); err != nil {
			return err
		}

		return nil
	})

	if err != nil {
		return "", err
	}

	return gameId, nil
}

// buildInQuery expands an IN (?) placeholder using sqlx while keeping the
// string IDs as parameters (avoiding manual quoting/injection). The caller
// rebinds the resulting query for Postgres before executing it.
func buildInQuery(query string, ids []string) (string, []interface{}, error) {
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		args[i] = id
	}

	query, fragArgs, err := sqlx.In(query, args)
	if err != nil {
		return "", nil, err
	}

	return query, fragArgs, nil
}
