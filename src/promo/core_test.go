package promo

import "testing"

// Indirim tabani: Premium paket ve free -> Premium yukseltmesi; ucretli yukseltmeler ve ekler disarida.
func TestCalculateSubtotalsDiscountBase(t *testing.T) {
	cases := []struct {
		name        string
		lines       []productLine
		wantGross   float64
		wantPremium float64
	}{
		{
			name:        "premium package with an add-on",
			lines:       []productLine{{ID: "premium", Price: 2790, Quantity: 1}, {ID: "qr_card", Price: 50, Quantity: 3}},
			wantGross:   2940,
			wantPremium: 2790,
		},
		{
			name: "free to premium upgrade with an add-on",
			lines: []productLine{
				{ID: "upgrade_free_premium", Price: 2790, Quantity: 1, UpgradeKind: "package", UpgradeFrom: "free", UpgradeTo: "premium"},
				{ID: "welcome_board", Price: 1000, Quantity: 1},
			},
			wantGross:   3790,
			wantPremium: 2790,
		},
		{
			name:        "free to classic upgrade",
			lines:       []productLine{{ID: "upgrade_free_plus", Price: 1790, Quantity: 1, UpgradeKind: "package", UpgradeFrom: "free", UpgradeTo: "plus"}},
			wantGross:   1790,
			wantPremium: 0,
		},
		{
			name:        "paid classic to premium upgrade",
			lines:       []productLine{{ID: "upgrade_plus_premium", Price: 1000, Quantity: 1, UpgradeKind: "package", UpgradeFrom: "plus", UpgradeTo: "premium"}},
			wantGross:   1000,
			wantPremium: 0,
		},
		{
			name:        "premium storage upgrade",
			lines:       []productLine{{ID: "premium_extra_storage", Price: 1000, Quantity: 2, UpgradeKind: "storage"}},
			wantGross:   2000,
			wantPremium: 0,
		},
	}
	for _, tc := range cases {
		gross, premium := calculateSubtotals(tc.lines)
		if gross != tc.wantGross || premium != tc.wantPremium {
			t.Errorf("%s: got gross=%.2f premium=%.2f, want gross=%.2f premium=%.2f",
				tc.name, gross, premium, tc.wantGross, tc.wantPremium)
		}
	}
}
