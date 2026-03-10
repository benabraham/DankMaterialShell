package brightness

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStateChanged_DDCPercentCorrection(t *testing.T) {
	state := func(class DeviceClass, percent int) State {
		return State{Devices: []Device{{Class: class, ID: "a", Current: 46, Max: 80, CurrentPercent: percent}}}
	}
	assert.True(t, stateChanged(state(ClassDDC, 57), state(ClassDDC, 58)))
	assert.False(t, stateChanged(state(ClassBacklight, 57), state(ClassBacklight, 58)), "the exponential curve reports its own percent")
}
