package routes

import "testing"

func TestAddonHiddenForEvent(t *testing.T) {
	cases := []struct {
		name        string
		fulfillment string
		granted     []int
		event       []int
		hidden      bool
	}{
		{"premium already has the ad zone", "digital", []int{4}, []int{3, 4}, true},
		{"classic can buy the ad zone", "digital", []int{4}, []int{3}, false},
		{"special package ads are managed by AddMoments", "digital", []int{4}, []int{2, 3, 5}, true},
		{"voice is in every paid package", "digital", []int{3}, []int{3}, true},
		{"printed banner is always offered", "physical", []int{2}, []int{2, 3, 5}, false},
		{"welcome board has no feature", "physical", []int{}, []int{3, 4}, false},
	}
	for _, c := range cases {
		if got := addonHiddenForEvent(c.fulfillment, c.granted, c.event); got != c.hidden {
			t.Errorf("%s: hidden=%v, want %v", c.name, got, c.hidden)
		}
	}
}
