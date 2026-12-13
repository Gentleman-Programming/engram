package agentops

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestReadInputs(t *testing.T) {
	for _, invalid := range []any{nil, "1", float64(-1), 1.2, math.NaN(), float64(0x1p63)} {
		if _, err := HistoryCursor(invalid); err == nil {
			t.Errorf("accepted cursor %v", invalid)
		}
	}
	if n, err := HistoryCursor(float64(42)); err != nil || n != 42 {
		t.Fatal(n, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := SearchPreviews(ctx, &store.Store{}, "query", store.SearchOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
