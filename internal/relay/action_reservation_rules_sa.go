package relay

import (
	"context"
	"encoding/json"
	"errors"
)

// updateReservationDispatch persists the brief actually sent to the member.
func (s *actionGrantStore) updateReservationDispatch(ctx context.Context, sessionID string, attempt int, d reservationDispatch) error {
	if s.db != nil {
		encoded, err := json.Marshal(d)
		if err != nil {
			return err
		}
		res, err := s.db.ExecContext(ctx, `UPDATE action_member_reservations SET dispatch_json=? WHERE session_id=? AND attempt=? AND state='starting'`, encoded, sessionID, attempt)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return errors.New("reservation_changed")
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.reservations[sessionID]
	if !ok || row.Attempt != attempt || row.State != reservationStarting {
		return errors.New("reservation_changed")
	}
	row.Dispatch = d
	s.reservations[sessionID] = row
	return nil
}
