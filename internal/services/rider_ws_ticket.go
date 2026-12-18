package services

import (
	"errors"
	"sync"
	"time"
)

var (
	errNilTicketService = errors.New("rider ws tickets: service unavailable")
	errTicketStoreFull  = errors.New("rider ws tickets: too many outstanding tickets")
)

const (
	// riderWSTicketsPerUser caps outstanding (unredeemed, unexpired) tickets per
	// rider. Issuing beyond it evicts that rider's oldest ticket, so a client
	// that requests a ticket per reconnect never gets an error, but a loop
	// cannot grow the map without bound.
	riderWSTicketsPerUser = 5
	// riderWSTicketsMax is a global backstop on the map size.
	riderWSTicketsMax = 100000
	// riderWSTicketSweepEvery bounds how often Issue does a full expiry scan.
	riderWSTicketSweepEvery = 30 * time.Second
)

// RiderWSTicketService issues short-lived one-time tickets that web builds use
// to open GET /ws without putting a long-lived JWT in the URL (query strings
// land in edge logs). POST /v1/rider/ws-ticket (Bearer) returns a ticket; the
// WS handler redeems it exactly once.
//
// In-memory on purpose: tickets live seconds, and the service runs as a single
// instance (see render.yaml). A restart drops outstanding tickets — the client
// simply requests a new one, same as after expiry.
type RiderWSTicketService struct {
	mu        sync.Mutex
	m         map[string]wsTicket
	byUser    map[int64][]string // issue order, oldest first
	ttl       time.Duration
	now       func() time.Time
	lastSweep time.Time
}

type wsTicket struct {
	userID  int64
	expires time.Time
}

// NewRiderWSTicketService returns a ticket service with a 60s ticket TTL.
func NewRiderWSTicketService() *RiderWSTicketService {
	return &RiderWSTicketService{
		m:      make(map[string]wsTicket),
		byUser: make(map[int64][]string),
		ttl:    60 * time.Second,
		now:    time.Now,
	}
}

// Issue stores a fresh one-time ticket for the rider and returns it with its
// TTL in seconds. At most riderWSTicketsPerUser tickets stay outstanding per
// rider; the oldest is evicted first.
func (s *RiderWSTicketService) Issue(userID int64) (string, int, error) {
	if s == nil {
		return "", 0, errNilTicketService
	}
	ticket, err := generateOpaqueToken(32)
	if err != nil {
		return "", 0, err
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.lastSweep) >= riderWSTicketSweepEvery || len(s.m) >= riderWSTicketsMax {
		s.sweepLocked(now)
	}
	// Per-user: drop this rider's expired / already-redeemed entries, then evict
	// the oldest live ones until there is room for the new ticket.
	list := s.byUser[userID][:0]
	for _, t := range s.byUser[userID] {
		if v, ok := s.m[t]; ok && !now.After(v.expires) {
			list = append(list, t)
		} else {
			delete(s.m, t)
		}
	}
	for len(list) >= riderWSTicketsPerUser {
		delete(s.m, list[0])
		list = list[1:]
	}
	if len(s.m) >= riderWSTicketsMax {
		s.setUserLocked(userID, list)
		return "", 0, errTicketStoreFull
	}
	s.m[ticket] = wsTicket{userID: userID, expires: now.Add(s.ttl)}
	s.setUserLocked(userID, append(list, ticket))
	return ticket, int(s.ttl.Seconds()), nil
}

func (s *RiderWSTicketService) setUserLocked(userID int64, list []string) {
	if len(list) == 0 {
		delete(s.byUser, userID)
		return
	}
	s.byUser[userID] = list
}

// sweepLocked removes every expired ticket. Caller holds s.mu.
func (s *RiderWSTicketService) sweepLocked(now time.Time) {
	s.lastSweep = now
	for k, v := range s.m {
		if now.After(v.expires) {
			delete(s.m, k)
		}
	}
	for uid, list := range s.byUser {
		kept := list[:0]
		for _, t := range list {
			if _, ok := s.m[t]; ok {
				kept = append(kept, t)
			}
		}
		s.setUserLocked(uid, kept)
	}
}

// RevokeUser drops every outstanding ticket of the rider (logout / account
// deletion), so a ticket minted just before cannot open a socket afterwards.
func (s *RiderWSTicketService) RevokeUser(userID int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.byUser[userID] {
		delete(s.m, t)
	}
	delete(s.byUser, userID)
}

// Redeem consumes a ticket: it is deleted on first use whether or not it is
// still valid, so a leaked URL can be replayed at most zero times after the
// legitimate connect.
func (s *RiderWSTicketService) Redeem(ticket string) (int64, bool) {
	// Nil-receiver safe: server wiring stores this in an interface field, and a
	// typed nil must behave as "no ticket auth", not panic.
	if s == nil || ticket == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[ticket]
	if !ok {
		return 0, false
	}
	delete(s.m, ticket)
	// byUser is cleaned lazily (Issue / sweep skip tickets no longer in m).
	if s.now().After(v.expires) {
		return 0, false
	}
	return v.userID, true
}
