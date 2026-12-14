package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
)

func TestDownloadTicketExpiresAtDeadline(t *testing.T) {
	now := time.Unix(1000, 0)
	s := Service{now: func() time.Time { return now }}
	c := downloadTicket{Project: "p", Bucket: "b", Object: "o", Actor: "a", ActorType: identity.PrincipalUser, Method: "GET", Expiry: now.Add(5 * time.Minute).Unix()}
	token, err := s.sign(c)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(5*time.Minute - time.Nanosecond)
	if _, err = s.verify("p", token); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Nanosecond)
	if _, err = s.verify("p", token); !errors.Is(err, ErrDenied) {
		t.Fatal(err)
	}
}
