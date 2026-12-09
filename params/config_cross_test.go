// ##CROSS: config
package params

import (
	"testing"

	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/stretchr/testify/assert"
)

// TestCrossBlobConfig pins the blob schedule of the CROSS networks to the v1.4.3 values.
// Upstream dropped the Osaka entry, so named forks now inherit the last configured schedule.
func TestCrossBlobConfig(t *testing.T) {
	var (
		cancun = &BlobConfig{Target: 3, Max: 6, UpdateFraction: 3338477}
		prague = &BlobConfig{Target: 6, Max: 9, UpdateFraction: 5007716}
	)
	for name, config := range map[string]*ChainConfig{
		"cross":     CrossChainConfig,
		"zonezero":  ZoneZeroChainConfig,
		"crossdev3": CrossDev3ChainConfig,
		"crossdev":  CrossDevChainConfig,
		"crosstest": CrossTestChainConfig,
	} {
		for fork, want := range map[forks.Fork]*BlobConfig{
			forks.Adventure:       nil,
			forks.Cancun:          cancun,
			forks.Prague:          prague,
			forks.Breakpoint:      prague,
			forks.BreakpointAlpha: prague,
			forks.BreakpointBravo: prague,
			forks.Osaka:           prague,
		} {
			if fork == forks.Osaka && config.OsakaTime == nil {
				continue // the schedule is never read for an unscheduled fork
			}
			assert.Equal(t, want, config.BlobConfig(fork), "%s %s", name, fork)
		}
	}
}

// Tests that Amsterdam, and Bogota which inherits its rules, are rejected on Istanbul chains.
func TestIstanbulRejectsAmsterdam(t *testing.T) {
	config := *CrossTestChainConfig
	assert.NoError(t, config.CheckConfigForkOrder())

	config.AmsterdamTime = newUint64(0)
	assert.ErrorContains(t, config.CheckConfigForkOrder(), "amsterdam is not supported on istanbul chains")

	config = *CrossTestChainConfig
	config.BogotaTime = newUint64(0)
	assert.ErrorContains(t, config.CheckConfigForkOrder(), "bogota is not supported on istanbul chains")
}
