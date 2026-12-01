package commands

import (
	"testing"

	"github.com/librescoot/uplink-service/internal/config"
)

func TestHonkRejectsOutOfRangeDuration(t *testing.T) {
	h := &Handler{cfg: &config.Config{}}
	for _, ms := range []float64{0, -100, 10001, 3.6e6} {
		if err := h.honk(map[string]any{"duration": ms}); err == nil {
			t.Errorf("duration %v ms accepted", ms)
		}
	}
}
