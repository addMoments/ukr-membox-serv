package liqpay

import (
	"membox-serv/src/payments"
	"testing"
)

// Ara durumlar basarisiz sayilmamali: 12 Temmuz 2026'da wait_secure "failed" yazildi, 1 dk sonra gelen
// success yok sayildi ve 1890 UAH'lik siparis hic islenmedi.
func TestClassifyStatus(t *testing.T) {
	cases := map[string]string{
		"success":     payments.OutcomePaid,
		"sandbox":     payments.OutcomePaid,
		"failure":     payments.OutcomeFailed,
		"error":       payments.OutcomeFailed,
		"reversed":    payments.OutcomeFailed,
		"wait_secure": payments.OutcomePending,
		"3ds_verify":  payments.OutcomePending,
		"otp_verify":  payments.OutcomePending,
		"processing":  payments.OutcomePending,
		"prepared":    payments.OutcomePending,
		"wait_accept": payments.OutcomePending,
		"":            payments.OutcomePending,
	}
	for status, want := range cases {
		if got := classifyStatus(status); got != want {
			t.Errorf("classifyStatus(%q) = %q, want %q", status, got, want)
		}
	}
}
