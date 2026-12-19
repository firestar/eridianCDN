package auth

import (
	"context"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// withLastActive fills each user's LastActive (v25 console team table):
// the latest authenticated request of any of the user's sessions or API
// credentials. Both are recorded by Authenticate / AuthenticateCredential
// at most once per lastSeenEvery (one minute), so this adds no writes. A
// user with neither keeps LastActive nil; a read error leaves users as
// they are.
func (s *Service) withLastActive(ctx context.Context, users []apiv1.User) []apiv1.User {
	if len(users) == 0 {
		return users
	}
	st, err := s.Store()
	if err != nil {
		return users
	}
	ids := make([]any, len(users))
	for i, u := range users {
		ids[i] = u.ID
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
	last := map[string]int64{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		for _, q := range []string{
			`SELECT user_id, MAX(last_seen_at) FROM auth_sessions WHERE user_id IN ` + in + ` GROUP BY user_id`,
			`SELECT user_id, MAX(last_used_at) FROM auth_api_credentials WHERE user_id IN ` + in + ` GROUP BY user_id`,
		} {
			rows, err := r.Query(q, ids...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				var n int64
				if err := rows.Scan(&id, &n); err != nil {
					rows.Close()
					return err
				}
				last[id] = max(last[id], n)
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.log.Warn("could not read user activity", "err", err)
		return users
	}
	for i := range users {
		if n := last[users[i].ID]; n > 0 {
			t := store.FromNanos(n).UTC()
			users[i].LastActive = &t
		}
	}
	return users
}
