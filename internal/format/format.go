// Package format renders money, quantities and dates for people.
package format

import (
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Number groups digits the Indian way (5,87,640). Whole values carry no paise;
// anything else is shown to two places.
func Number(d decimal.Decimal) string {
	d = d.Round(2)
	places := int32(2)
	if d.IsInteger() {
		places = 0
	}
	return group(d, places)
}

// Rupees is Number with a ₹ prefix.
func Rupees(d decimal.Decimal) string {
	if d.IsNegative() {
		return "-₹" + Number(d.Abs())
	}
	return "₹" + Number(d)
}

// Qty groups like Number but keeps up to three decimals, trimmed (1,200 / 2.5).
func Qty(d decimal.Decimal) string {
	d = d.Round(3)
	if d.IsInteger() {
		return group(d, 0)
	}
	s := group(d, 3)
	return strings.TrimRight(s, "0")
}

// Date renders 12 Dec 2026.
func Date(t time.Time) string {
	return t.Format("2 Jan 2006")
}

func group(d decimal.Decimal, places int32) string {
	s := d.Abs().StringFixed(places)
	intPart, frac, _ := strings.Cut(s, ".")
	if len(intPart) > 3 {
		head, tail := intPart[:len(intPart)-3], intPart[len(intPart)-3:]
		var parts []string
		for len(head) > 2 {
			parts = append([]string{head[len(head)-2:]}, parts...)
			head = head[:len(head)-2]
		}
		parts = append([]string{head}, parts...)
		intPart = strings.Join(parts, ",") + "," + tail
	}
	out := intPart
	if frac != "" {
		out += "." + frac
	}
	if d.IsNegative() {
		out = "-" + out
	}
	return out
}
