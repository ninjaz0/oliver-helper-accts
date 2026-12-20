package main

import "time"

// Backdrop values for the data-backdrop root attribute (docs §1, §7.1).
const (
	backdropTranslucent = "translucent"
	backdropSolid       = "solid"
)

// accessibilityPollInterval bounds how quickly a "reduce transparency" change reaches
// every window (acceptance: within 1 s, no restart).
const accessibilityPollInterval = 750 * time.Millisecond

// backdrops returns the data-backdrop value for every window.
func backdrops() map[string]string {
	return map[string]string{
		windowPopover:  detectBackdrop(windowPopover),
		windowSettings: detectBackdrop(windowSettings),
		windowLogin:    detectBackdrop(windowLogin),
	}
}

// pollAccessibility calls onChange whenever sample() flips, until stop closes.
func pollAccessibility(stop <-chan struct{}, sample func() bool, onChange func()) {
	last := sample()
	t := time.NewTicker(accessibilityPollInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if v := sample(); v != last {
			last = v
			onChange()
		}
	}
}
