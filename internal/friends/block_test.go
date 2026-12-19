package friends

import "testing"

// blockTargetSees is the single rule for whether a block is announced to the
// person blocked: only when it ends a relationship they could already see.
func TestBlockTargetSees(t *testing.T) {
	accepted := pair(me, them, StateAccepted, me)
	pendingByMe := pair(me, them, StatePending, me)
	pendingByThem := pair(me, them, StatePending, them)
	blockedByMe := pair(me, them, StateBlocked, me)
	blockedByThem := pair(me, them, StateBlocked, them)

	cases := []struct {
		name     string
		existing *friendshipRow
		want     bool
	}{
		{"no prior row", nil, false},
		{"blocked by them", &blockedByThem, false},
		{"blocked by me already", &blockedByMe, false},
		{"accepted", &accepted, true},
		{"pending requested by me", &pendingByMe, true},
		{"pending requested by them", &pendingByThem, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := blockTargetSees(tc.existing, me, them); got != tc.want {
				t.Errorf("blockTargetSees = %v, want %v", got, tc.want)
			}
		})
	}
}
