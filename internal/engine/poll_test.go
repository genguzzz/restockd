package engine

import (
	"slices"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
)

func TestWatchedProducts(t *testing.T) {
	watches := []domain.Watch{
		{ProductID: "46", Enabled: true, Notify: true},
		{ProductID: "46", Enabled: true, AutoOrder: true},
		{ProductID: "108", Enabled: true, AutoOrder: true},
		{ProductID: "7", Enabled: false, Notify: true},
	}
	if got := watchedProducts(watches); !slices.Equal(got, []string{"46", "108"}) {
		t.Fatalf("unexpected watched products %v", got)
	}
}
