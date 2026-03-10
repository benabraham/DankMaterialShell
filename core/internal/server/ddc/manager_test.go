package ddc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetStateReportsRequestedBrightness(t *testing.T) {
	const id = "ddc:i2c-9001"
	dev := DeviceCapabilities{
		DeviceID: id,
		Bus:      9001,
		Features: []FeatureInfo{{Code: VCPBrightness, Type: VCPTypeContinuous, Current: 40, Max: 80}},
	}
	m := &Manager{
		debounceTimers:  make(map[featureKey]*time.Timer),
		debouncePending: make(map[featureKey]pendingSet),
		writing:         make(map[featureKey]pendingSet),
		state:           State{Devices: []DeviceCapabilities{dev}},
	}
	m.capCache.Store(id, &dev)
	reported := func() [2]int {
		feat := m.GetState().Devices[0].Features[0]
		return [2]int{feat.Current, feat.Percent()}
	}

	key := featureKey{id, VCPBrightness}
	requested := 57
	m.writing[key] = pendingSet{value: 46, percent: &requested, generation: 2}
	m.finishWrite(key, 1)
	assert.Equal(t, [2]int{46, 57}, reported(), "an older write must not clear a newer one")

	m.finishWrite(key, 2)
	assert.Equal(t, [2]int{40, 50}, reported())

	require.NoError(t, m.SetBrightnessPercent(id, 140))
	m.updateFeatureInState(id, VCPBrightness, 60)
	assert.Equal(t, [2]int{80, 100}, reported(), "an older write finishing must not hide the pending one")

	m.WaitPending()
	assert.Empty(t, m.writing)
	assert.Equal(t, [2]int{60, 75}, reported(), "a failed write must not leave its value behind")
}
