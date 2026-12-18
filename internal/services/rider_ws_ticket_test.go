package services

import (
	"testing"
	"time"
)

func TestRiderWSTicket_IssueRedeemOneTime(t *testing.T) {
	svc := NewRiderWSTicketService()
	ticket, ttl, err := svc.Issue(42)
	if err != nil || ticket == "" || ttl <= 0 {
		t.Fatalf("Issue: %v ticket=%q ttl=%d", err, ticket, ttl)
	}
	uid, ok := svc.Redeem(ticket)
	if !ok || uid != 42 {
		t.Fatalf("Redeem: ok=%v uid=%d want 42", ok, uid)
	}
	// One-time: the second redeem must fail.
	if _, ok := svc.Redeem(ticket); ok {
		t.Fatalf("ticket redeemed twice")
	}
}

func TestRiderWSTicket_Expiry(t *testing.T) {
	svc := NewRiderWSTicketService()
	base := time.Now()
	svc.now = func() time.Time { return base }
	ticket, _, err := svc.Issue(7)
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return base.Add(61 * time.Second) }
	if _, ok := svc.Redeem(ticket); ok {
		t.Fatalf("expired ticket must not redeem")
	}
}

func TestRiderWSTicket_NilSafe(t *testing.T) {
	var svc *RiderWSTicketService
	if _, ok := svc.Redeem("x"); ok {
		t.Fatalf("nil service must not redeem")
	}
	if _, _, err := svc.Issue(1); err == nil {
		t.Fatalf("nil service must not issue")
	}
}

func TestRiderWSTicket_UnknownTicket(t *testing.T) {
	svc := NewRiderWSTicketService()
	if _, ok := svc.Redeem("never-issued"); ok {
		t.Fatalf("unknown ticket must not redeem")
	}
}

func TestRiderWSTicket_PerUserCapEvictsOldest(t *testing.T) {
	svc := NewRiderWSTicketService()
	var tickets []string
	for i := 0; i < riderWSTicketsPerUser+2; i++ {
		tk, _, err := svc.Issue(9)
		if err != nil {
			t.Fatal(err)
		}
		tickets = append(tickets, tk)
	}
	if n := len(svc.m); n != riderWSTicketsPerUser {
		t.Fatalf("outstanding tickets = %d, want %d", n, riderWSTicketsPerUser)
	}
	if _, ok := svc.Redeem(tickets[0]); ok {
		t.Fatal("oldest ticket should have been evicted")
	}
	if uid, ok := svc.Redeem(tickets[len(tickets)-1]); !ok || uid != 9 {
		t.Fatalf("newest ticket must redeem, ok=%v uid=%d", ok, uid)
	}
	// Another rider is unaffected by rider 9's cap.
	if _, _, err := svc.Issue(10); err != nil {
		t.Fatal(err)
	}
}

func TestRiderWSTicket_SweepPurgesExpired(t *testing.T) {
	svc := NewRiderWSTicketService()
	base := time.Now()
	svc.now = func() time.Time { return base }
	for uid := int64(1); uid <= 20; uid++ {
		if _, _, err := svc.Issue(uid); err != nil {
			t.Fatal(err)
		}
	}
	svc.now = func() time.Time { return base.Add(2 * time.Minute) }
	if _, _, err := svc.Issue(99); err != nil {
		t.Fatal(err)
	}
	if len(svc.m) != 1 || len(svc.byUser) != 1 {
		t.Fatalf("after sweep m=%d byUser=%d, want 1/1", len(svc.m), len(svc.byUser))
	}
}

func TestRiderWSTicket_RevokeUser(t *testing.T) {
	svc := NewRiderWSTicketService()
	tk, _, _ := svc.Issue(5)
	other, _, _ := svc.Issue(6)
	svc.RevokeUser(5)
	if _, ok := svc.Redeem(tk); ok {
		t.Fatal("revoked user's ticket must not redeem")
	}
	if _, ok := svc.Redeem(other); !ok {
		t.Fatal("other user's ticket must still redeem")
	}
}
