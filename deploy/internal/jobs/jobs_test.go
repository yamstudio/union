package jobs

import (
	"testing"

	"yamstudio.unicorn/deploy/internal/request"
)

func TestOwnershipTerminalAndPruning(t *testing.T) {
	s := NewStore(10, 3)
	j, err := s.Create("a", request.Deployment{}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("b", j.ID); ok {
		t.Fatal("another namespace read the job")
	}
	s.Update(j.ID, State("bogus"), "")
	if g, _ := s.Get("a", j.ID); g.State != Queued {
		t.Fatal("an unknown state was accepted")
	}
	s.Update(j.ID, Healthy, "")
	s.Update(j.ID, Failed, "late")
	if g, _ := s.Get("a", j.ID); g.State != Healthy {
		t.Fatal("a terminal job changed")
	}
	if _, err := s.Create("a", request.Deployment{}, false, ""); err != nil {
		t.Fatal("the namespace stayed locked after the job ended")
	}
	for i := 0; i < 6; i++ {
		x, err := s.Create("c", request.Deployment{}, false, "")
		if err != nil {
			t.Fatal(err)
		}
		s.Update(x.ID, Failed, "")
	}
	if len(s.jobs) > 4 {
		t.Fatalf("history not bounded: %d", len(s.jobs))
	}
}
