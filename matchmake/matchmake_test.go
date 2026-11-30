package matchmake

import (
	"github.com/stretchr/testify/assert"
	"github.com/tengen-io/server/models"
	"strconv"
	"testing"
	"time"
)

type inMemoryPool struct {
	pool    []models.MatchmakingRequest
	matches []struct{ i, j models.MatchmakingRequest }
}

func (p *inMemoryPool) requests() ([]models.MatchmakingRequest, error) {
	return p.pool, nil
}

func (p *inMemoryPool) match(i, j models.MatchmakingRequest) error {
	p.matches = append(p.matches, struct{ i, j models.MatchmakingRequest }{i, j})
	return nil
}

func Test_tick(t *testing.T) {
	testCases := []struct {
		name     string
		requests []models.MatchmakingRequest
		expected []struct{ i, j string }
	}{
		{
			"within delta",
			[]models.MatchmakingRequest{r(1, 1, 5, 3), r(2, 2, 3, 3)},
			[]struct{ i, j string }{{"1", "2"}},
		},
		{
			"every request is consumed at most once",
			// Three mutually-compatible requests: the first pair must not be
			// broken up, and the leftover request must not be paired twice.
			[]models.MatchmakingRequest{
				r(1, 1, 5, 10),
				r(2, 2, 5, 10),
				r(3, 3, 5, 10),
			},
			[]struct{ i, j string }{{"1", "2"}},
		},
		{
			"structurally equal requests still distinguished by id",
			// Same rank/delta but different ids/users: consumed tracking must
			// rely on the primary key rather than value equality.
			[]models.MatchmakingRequest{
				r(10, 100, 5, 10),
				r(20, 200, 5, 10),
			},
			[]struct{ i, j string }{{"10", "20"}},
		},
		{
			"no compatible pair",
			[]models.MatchmakingRequest{r(1, 1, 100, 1), r(2, 2, 0, 1)},
			[]struct{ i, j string }{},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			pool := inMemoryPool{
				pool:    testCase.requests,
				matches: make([]struct{ i, j models.MatchmakingRequest }, 0),
			}

			matchmaker := newMatchmaker(&pool, time.Duration(1)*time.Second)
			matches, err := matchmaker.tick()
			assert.NoError(t, err)

			found := 0
		expected:
			for _, expected := range testCase.expected {
				for _, match := range matches {
					if (match.i.Id == expected.i || match.i.Id == expected.j) &&
						(match.j.Id == expected.i || match.j.Id == expected.j) {
						found++
						continue expected
					}
				}
			}

			assert.Len(t, testCase.expected, found)

			// No request id appears in more than one produced pair.
			seen := make(map[string]int)
			for _, m := range matches {
				seen[m.i.Id]++
				seen[m.j.Id]++
			}
			for id, count := range seen {
				assert.Equal(t, 1, count, "request %s was selected more than once in a round", id)
			}
		})
	}
}

func r(id int64, user int, rank, delta int) models.MatchmakingRequest {
	return models.MatchmakingRequest{
		NodeFields: models.NodeFields{Id: strconv.FormatInt(id, 10)},
		Queue:      "",
		User: models.User{
			NodeFields: models.NodeFields{
				Id: strconv.Itoa(user),
			},
		},
		Rank:       rank,
		Delta:      delta,
	}
}
