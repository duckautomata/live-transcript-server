package auth

import (
	"fmt"
	"testing"
	"time"
)

// The budget gives AccountFreeFailures allowances, then one per interval:
// a wait never longer than one interval, never escalating, and per account.
func TestAccountThrottleBudget(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	a := NewAccountThrottle()
	a.now = func() time.Time { return now }

	for i := 0; i < AccountFreeFailures; i++ {
		if wait := a.Take("doki"); wait != 0 {
			t.Fatalf("allowance %d refused for %v; the first %d must be free", i+1, wait, AccountFreeFailures)
		}
	}
	if !a.Exhausted("doki") {
		t.Error("Exhausted = false with the whole budget spent")
	}
	if wait := a.Take("doki"); wait != AccountFailureInterval {
		t.Fatalf("past the budget Take = %v, want one interval", wait)
	}
	// Refusing reserved nothing: the wait does not grow however often it is asked.
	for i := 0; i < 50; i++ {
		a.Take("doki")
	}
	if wait := a.Take("doki"); wait != AccountFailureInterval {
		t.Errorf("after 50 refused attempts the wait is %v; refusals must not escalate", wait)
	}
	// Another account, or an unknown name, has a budget of its own.
	if a.Exhausted("mint") || a.Take("mint") != 0 {
		t.Error("one account's budget held another back")
	}

	// One interval later there is exactly one allowance.
	now = now.Add(AccountFailureInterval)
	if wait := a.Take("doki"); wait != 0 {
		t.Fatalf("an interval later Take = %v, want an allowance", wait)
	}
	if wait := a.Take("doki"); wait != AccountFailureInterval {
		t.Errorf("a second allowance in the same interval: wait %v", wait)
	}

	// Left alone, the whole budget comes back.
	now = now.Add(AccountFreeFailures * AccountFailureInterval)
	if a.Exhausted("doki") {
		t.Fatal("still exhausted after a whole refill")
	}
	for i := 0; i < AccountFreeFailures; i++ {
		if a.Take("doki") != 0 {
			t.Fatalf("allowance %d of a refilled budget refused", i+1)
		}
	}

	var none *AccountThrottle
	if none.Take("x") != 0 || none.Exhausted("x") || none.Trusted("x", "1") || none.Reset("x") {
		t.Error("a nil throttle must be a no-op")
	}
	none.Refund("x")
	none.Trust("x", "1")
	none.Forget("x")
}

// A right password gives its reservation back, so only wrong ones spend the
// budget; the operator's reset refills it and says whether it was holding
// anyone back.
func TestAccountThrottleRefundAndReset(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	a := NewAccountThrottle()
	a.now = func() time.Time { return now }

	for i := 0; i < 3*AccountFreeFailures; i++ {
		if a.Take("doki") != 0 {
			t.Fatalf("check %d refused although every one so far was refunded", i+1)
		}
		a.Refund("doki")
	}
	if a.Exhausted("doki") {
		t.Error("refunded checks spent the budget")
	}

	for i := 0; i < AccountFreeFailures-1; i++ {
		a.Take("doki")
	}
	if a.Reset("doki") {
		t.Error("Reset reported a budget with one allowance left as holding sign-ins back")
	}
	for i := 0; i < AccountFreeFailures; i++ {
		a.Take("doki")
	}
	if !a.Reset("doki") {
		t.Error("Reset of a spent budget reported nothing to clear")
	}
	if a.Exhausted("doki") || a.Take("doki") != 0 {
		t.Error("Reset did not refill the budget")
	}
	if a.Reset("nobody") {
		t.Error("Reset of an account never seen reported a lock")
	}
	// A refund after a reset does not run the budget past full.
	a.Reset("doki")
	a.Refund("doki")
	for i := 0; i < AccountFreeFailures; i++ {
		if a.Take("doki") != 0 {
			t.Fatalf("allowance %d refused after reset", i+1)
		}
	}
	if a.Take("doki") == 0 {
		t.Error("a refund after a reset added an allowance past the budget")
	}
}

// Trusted addresses: kept per account for trustedAddressTTL, bounded in
// number, and gone with Forget, which also drops the budget.
func TestAccountThrottleTrustedAddresses(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	a := NewAccountThrottle()
	a.now = func() time.Time { return now }

	a.Trust("doki", "203.0.113.1")
	if !a.Trusted("doki", "203.0.113.1") {
		t.Fatal("a trusted address is not trusted")
	}
	if a.Trusted("doki", "203.0.113.2") || a.Trusted("mint", "203.0.113.1") || a.Trusted("doki", "") {
		t.Error("trust leaked to another address or account")
	}
	a.Trust("doki", "")
	if a.Trusted("doki", "") {
		t.Error("an empty address was trusted")
	}

	now = now.Add(trustedAddressTTL - time.Second)
	if !a.Trusted("doki", "203.0.113.1") {
		t.Error("trust ended before its time")
	}
	now = now.Add(2 * time.Second)
	if a.Trusted("doki", "203.0.113.1") {
		t.Error("trust outlived trustedAddressTTL")
	}

	// Past the bound the least recent address is forgotten.
	for i := 0; i <= maxTrustedAddresses; i++ {
		now = now.Add(time.Second)
		a.Trust("doki", fmt.Sprintf("198.51.100.%d", i))
	}
	if a.Trusted("doki", "198.51.100.0") {
		t.Error("the least recent address survived past the bound")
	}
	if !a.Trusted("doki", fmt.Sprintf("198.51.100.%d", maxTrustedAddresses)) || !a.Trusted("doki", "198.51.100.1") {
		t.Error("a recent address was dropped")
	}

	for i := 0; i < AccountFreeFailures; i++ {
		a.Take("doki")
	}
	a.Forget("doki")
	if a.Trusted("doki", "198.51.100.1") || a.Exhausted("doki") {
		t.Error("Forget kept the account's trust or its spent budget")
	}
}

// The sweep drops entries with a whole budget and nothing trusted, and keeps
// the rest, so a scan of usernames cannot grow the table for ever.
func TestAccountThrottleSweep(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	a := NewAccountThrottle()
	a.now = func() time.Time { return now }
	a.Trust("kept", "203.0.113.1")
	for i := 0; i < AccountFreeFailures; i++ {
		a.Take("spent")
	}
	for i := 0; i < 2000; i++ {
		a.Take(fmt.Sprintf("scan-%d", i))
	}
	// One interval later every scanned name has refilled; the next sweep,
	// which runs every 1024 calls, finds them.
	now = now.Add(AccountFailureInterval)
	for i := 0; i < 1100; i++ {
		a.Take("trigger")
		a.Refund("trigger")
	}
	a.mu.Lock()
	n := len(a.entries)
	_, kept := a.entries["kept"]
	_, spent := a.entries["spent"]
	a.mu.Unlock()
	if !kept || !spent {
		t.Errorf("the sweep dropped an entry still doing a job: kept=%v spent=%v", kept, spent)
	}
	if n > 10 {
		t.Errorf("%d entries left after the sweep, want the scanned names gone", n)
	}
}
