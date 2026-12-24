package pg

import "testing"

func TestBeside(t *testing.T) {
	for _, c := range []struct {
		slots, senders int
		ok             bool
	}{{2, 3, true}, {1, 9, false}, {9, 2, false}} {
		if err := (&Info{FreeSlots: c.slots, FreeSenders: c.senders}).Beside(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}
