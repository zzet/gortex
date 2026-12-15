package serverstack

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/indexer"
)

func TestCoordinatorLimitsFromViewsConfig(t *testing.T) {
	cases := []struct {
		name  string
		views config.ViewsConfig
		want  indexer.CoordinatorLimits
		warns int
	}{
		{"unset parks with a derived cap", config.ViewsConfig{}, indexer.CoordinatorLimits{Parking: true}, 0},
		{"explicit bounds", config.ViewsConfig{MaxLiveCoordinators: 4, CoordinatorMemoryBudget: 1 << 31},
			indexer.CoordinatorLimits{Parking: true, MaxLive: 4, MemoryBudget: 1 << 31}, 0},
		{"off", config.ViewsConfig{CoordinatorParking: "off", MaxLiveCoordinators: 4},
			indexer.CoordinatorLimits{MaxLive: 4}, 0},
		{"unrecognised switch stays on", config.ViewsConfig{CoordinatorParking: "sometimes"},
			indexer.CoordinatorLimits{Parking: true}, 1},
		{"negative bounds are unset", config.ViewsConfig{MaxLiveCoordinators: -2, CoordinatorMemoryBudget: -1},
			indexer.CoordinatorLimits{Parking: true}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			assert.Equal(t, tc.want, coordinatorLimits(tc.views, zap.New(core)))
			assert.Equal(t, tc.warns, logs.Len())
		})
	}
}
