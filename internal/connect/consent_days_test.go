package connect

import "testing"

func TestSetConsentMaxDays(t *testing.T) {
	s := &Service{ConsentMaxDays: 180}
	if s.consentMaxDays() != 180 {
		t.Fatalf("initial = %d", s.consentMaxDays())
	}
	s.SetConsentMaxDays(30)
	if s.consentMaxDays() != 30 {
		t.Fatalf("after set = %d", s.consentMaxDays())
	}
}
