package store_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/BreadGenie/runway-controller/cache/store"
	"github.com/BreadGenie/runway-controller/cache/store/storetest"
)

// One Team must not be able to fill every index slot of the shared regional
// store: past its share it evicts its own oldest entries, and a full index
// evicts from whichever Team holds the most, never refusing everyone.
func TestTenantsCannotStarveTheSharedIndex(t *testing.T) {
	_, one := teamGarage(t)
	_, two := teamGarage(t)
	_, three := teamGarage(t)
	service := storetest.Start(t, func(c *store.Config) { c.Buckets = buckets{1: one, 2: two, 3: three} })
	teamOne, teamTwo, teamThree := teamGrant(t, service, 1), teamGrant(t, service, 2), teamGrant(t, service, 3)
	const share = 128
	for i := 0; i <= share; i++ { // one past the share
		service.Save(t, teamOne, "one-"+strconv.Itoa(i), "x")
	}
	if status, _ := service.Lookup(t, teamOne, "one-0"); status != 204 {
		t.Fatal("a Team past its share kept its oldest entry", status)
	}
	if status, _ := service.Lookup(t, teamOne, "one-"+strconv.Itoa(share)); status != 200 {
		t.Fatal("newest entry missing", status)
	}
	for i := 0; i < share; i++ {
		service.Save(t, teamThree, "three-"+strconv.Itoa(i), "x")
	}
	service.SweepNow()
	// The index is now full with two Teams at their share; a third still saves.
	if id := service.Save(t, teamTwo, "two", "x"); id <= 0 {
		t.Fatal("third Team refused")
	}
	if status, _ := service.Lookup(t, teamTwo, "two"); status != 200 {
		t.Fatal(status)
	}
	if service.Entries() > 256 {
		t.Fatal("index exceeded its bound", service.Entries())
	}
}

// Under byte pressure, the Team causing it evicts its own entries first once
// it holds the most bytes; a small Team's entry survives a large Team's churn.
func TestByteEvictionTakesFromTheLargestTenantFirst(t *testing.T) {
	_, one := teamGarage(t)
	_, two := teamGarage(t)
	service := storetest.Start(t, func(c *store.Config) { c.Buckets = buckets{1: one, 2: two} })
	big, small := teamGrant(t, service, 1), teamGrant(t, service, 2)
	kib := strings.Repeat("x", 1024)
	service.Save(t, small, "small", kib)
	for i := 0; i < 8; i++ {
		service.Save(t, big, "big-"+strconv.Itoa(i), kib)
	}
	if status, data := service.Restore(t, small, "small"); status != 200 || data != kib {
		t.Fatal("a large Team's churn evicted a small Team's only entry", status)
	}
	if status, _ := service.Lookup(t, big, "big-7"); status != 200 {
		t.Fatal("newest large-Team entry missing", status)
	}
}

// A reservation that cannot get its bytes must not evict anything for its slot:
// a refused request leaves every entry it would have displaced in place.
func TestRefusedReservationEvictsNothing(t *testing.T) {
	_, one := teamGarage(t)
	service := storetest.Start(t, func(c *store.Config) {
		c.Buckets = buckets{1: one}
		c.MaxArchiveBytes = 4096
	})
	team := teamGrant(t, service, 1)
	if status, _ := service.Reserve(t, team, "held", 3000); status != 201 {
		t.Fatal("reserve held", status) // unpublished, so its bytes cannot be evicted
	}
	for i := 0; i < 127; i++ { // the Team is now at its 128-entry share
		service.Save(t, team, "tiny-"+strconv.Itoa(i), "x")
	}
	if status, _ := service.Reserve(t, team, "big", 2000); status != 409 {
		t.Fatal("a reservation that cannot fit was accepted", status)
	}
	if status, _ := service.Lookup(t, team, "tiny-0"); status != 200 {
		t.Fatal("a refused reservation evicted an entry for its slot", status)
	}
}
