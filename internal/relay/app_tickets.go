package relay

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sync"
	"time"
)

const (
	appViewTicketTTL      = 60 * time.Second
	appViewTicketMax      = 64
	appViewTicketMaxBytes = 16 << 20
)

var errAppViewTicketCapacity = errors.New("app_view_ticket_capacity")

type appViewTicket struct {
	Owner     string
	InstallID string
	View      string
	Sha256    string
	ExpiresAt time.Time
	body      []byte
}

type appTicketStore struct {
	mu      sync.Mutex
	tickets map[string]appViewTicket
	bytes   int
	now     func() time.Time
}

func (s *appTicketStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *appTicketStore) issue(ticket appViewTicket, body []byte) (string, time.Time, error) {
	var entropy [24]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", time.Time{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(entropy[:])
	if len(body) > appViewTicketMaxBytes {
		return "", time.Time{}, errAppViewTicketCapacity
	}
	now := s.clock()
	ticket.ExpiresAt = now.Add(appViewTicketTTL)
	ticket.body = append([]byte(nil), body...)
	s.mu.Lock()
	if s.tickets == nil {
		s.tickets = make(map[string]appViewTicket)
	}
	for key, value := range s.tickets {
		if !now.Before(value.ExpiresAt) {
			delete(s.tickets, key)
			s.bytes -= len(value.body)
		}
	}
	if len(s.tickets) >= appViewTicketMax || s.bytes+len(ticket.body) > appViewTicketMaxBytes {
		s.mu.Unlock()
		return "", time.Time{}, errAppViewTicketCapacity
	}
	s.tickets[token] = ticket
	s.bytes += len(ticket.body)
	s.mu.Unlock()
	return token, ticket.ExpiresAt, nil
}

func (s *appTicketStore) redeem(token string) (appViewTicket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ticket, found := s.tickets[token]
	if !found {
		return appViewTicket{}, false
	}
	delete(s.tickets, token)
	s.bytes -= len(ticket.body)
	if !s.clock().Before(ticket.ExpiresAt) {
		return appViewTicket{}, false
	}
	return ticket, true
}
