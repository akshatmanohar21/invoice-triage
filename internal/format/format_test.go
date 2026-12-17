package format

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestNumber(t *testing.T) {
	cases := map[string]string{
		"587640":     "5,87,640",
		"1200":       "1,200",
		"15000":      "15,000",
		"999":        "999",
		"0":          "0",
		"100000":     "1,00,000",
		"12345678":   "1,23,45,678",
		"40800.00":   "40,800",
		"48144.50":   "48,144.50",
		"250":        "250",
		"0.5":        "0.50",
		"101480.00":  "1,01,480",
		"-1500":      "-1,500",
		"1234567.89": "12,34,567.89",
	}
	for in, want := range cases {
		if got := Number(decimal.RequireFromString(in)); got != want {
			t.Errorf("Number(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestRupees(t *testing.T) {
	if got := Rupees(decimal.RequireFromString("587640.00")); got != "₹5,87,640" {
		t.Errorf("got %q", got)
	}
	if got := Rupees(decimal.RequireFromString("-250")); got != "-₹250" {
		t.Errorf("got %q", got)
	}
}

func TestQty(t *testing.T) {
	cases := map[string]string{"1200.000": "1,200", "2.500": "2.5", "480": "480", "0.125": "0.125"}
	for in, want := range cases {
		if got := Qty(decimal.RequireFromString(in)); got != want {
			t.Errorf("Qty(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestDate(t *testing.T) {
	if got := Date(time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)); got != "12 Dec 2026" {
		t.Errorf("got %q", got)
	}
	if got := Date(time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)); got != "11 Jan 2027" {
		t.Errorf("got %q", got)
	}
}
