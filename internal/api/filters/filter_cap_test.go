package filters

import (
	"errors"
	"testing"
	"time"
)

// TestFilterCap: at the cap every create call fails with ErrTooManyFilters
// and installs nothing; an uninstalled or expired filter frees its slot.
func TestFilterCap(t *testing.T) {
	fa := NewFilterAPIWithLimit(g41NewAPI(), time.Hour, 3)
	defer fa.Close()

	idLog, err := fa.NewFilter(FilterCriteria{})
	if err != nil {
		t.Fatal(err)
	}
	idBlock, err := fa.NewBlockFilter()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fa.NewPendingTransactionFilter(); err != nil {
		t.Fatal(err)
	}
	installed := func() int {
		fa.filtersMu.Lock()
		defer fa.filtersMu.Unlock()
		return len(fa.filters) + fa.reserved
	}

	creates := map[string]func() error{
		"eth_newFilter":                   func() error { _, err := fa.NewFilter(FilterCriteria{}); return err },
		"eth_newBlockFilter":              func() error { _, err := fa.NewBlockFilter(); return err },
		"eth_newPendingTransactionFilter": func() error { _, err := fa.NewPendingTransactionFilter(); return err },
	}
	for name, create := range creates {
		if err := create(); !errors.Is(err, ErrTooManyFilters) {
			t.Fatalf("%s at the cap: err %v, want ErrTooManyFilters", name, err)
		}
		if n := installed(); n != 3 {
			t.Fatalf("%s at the cap installed something: %d filters", name, n)
		}
	}

	// uninstall frees a slot, the next create takes it and fills the cap again
	if !fa.UninstallFilter(idLog) {
		t.Fatal("uninstall of a log filter")
	}
	if _, err := fa.NewBlockFilter(); err != nil {
		t.Fatalf("create after uninstall: %v", err)
	}
	if _, err := fa.NewFilter(FilterCriteria{}); !errors.Is(err, ErrTooManyFilters) {
		t.Fatalf("cap refilled: err %v", err)
	}
	if !fa.UninstallFilter(idBlock) {
		t.Fatal("uninstall of a block filter")
	}
	if _, err := fa.NewFilter(FilterCriteria{}); err != nil {
		t.Fatalf("create after second uninstall: %v", err)
	}
}

// TestFilterCapExpiryFreesSlots: filters dropped by the timeout loop give
// their slots back.
func TestFilterCapExpiryFreesSlots(t *testing.T) {
	fa := NewFilterAPIWithLimit(g41NewAPI(), 10*time.Millisecond, 2)
	defer fa.Close()
	for i := 0; i < 2; i++ {
		if _, err := fa.NewBlockFilter(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fa.NewBlockFilter(); !errors.Is(err, ErrTooManyFilters) {
		t.Fatalf("at the cap: err %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := fa.NewBlockFilter(); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expired filters never freed their slots")
}

func TestFilterCapDefault(t *testing.T) {
	for _, n := range []int{0, -1} {
		fa := NewFilterAPIWithLimit(g41NewAPI(), time.Hour, n)
		if fa.max != DefaultMaxFilters {
			t.Errorf("limit %d: max %d, want %d", n, fa.max, DefaultMaxFilters)
		}
		fa.Close()
	}
	fa := NewFilterAPI(g41NewAPI(), time.Hour)
	defer fa.Close()
	if fa.max != DefaultMaxFilters {
		t.Errorf("NewFilterAPI max %d", fa.max)
	}
}
