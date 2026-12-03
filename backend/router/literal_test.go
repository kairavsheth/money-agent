package router

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAmountAppears(t *testing.T) {
	cases := []struct {
		name, input, value string
		want               bool
	}{
		{"indian grouping vs plain", "Rs.1,23,456.50 debited", "123456.5", true},
		{"indian grouping vs plain 2dp", "Rs.1,23,456.50 debited", "123456.50", true},
		{"western grouping value", "debited 123456.50", "1,23,456.50", true},
		{"Rs. in input", "Rs.500 spent at store", "500.00", true},
		{"Rs. in input trailing dot", "spent Rs.500.", "500", true},
		{"Rs in input", "Rs 500 spent", "500", true},
		{"INR in input", "INR 500.00 spent", "500", true},
		{"rupee sign in input", "₹500 spent", "500", true},
		{"rupee prefix in value", "500 spent", "₹500", true},
		{"Rs. prefix in value", "500 spent", "Rs.500", true},
		{"INR prefix in value", "500 spent", "INR 500", true},
		{"lowercase inr prefix in value", "500 spent", "inr500", true},
		{"substring must not match", "Rs.1,234.50 debited", "234.5", false},
		{"substring of whole must not match", "paid 1234", "234", false},
		{"prefix must not match", "paid 1234", "123", false},
		{"decimal substring must not match", "paid 12.50", "2.5", false},
		{"fraction differs", "paid 12.50", "12.51", false},
		{"sign stripped negative", "paid 500", "-500", true},
		{"sign stripped positive", "paid 500", "+500", true},
		{"number value", "paid 500", "500", true},
		{"leading zeros", "paid 0500", "500", true},
		{"zero", "balance 0.00", "0", true},
		{"reference as amount ok", "Ref 123456789012 paid 50", "123456789012", true},
		{"value absent", "paid 500", "501", false},
		{"not a number", "paid 500", "abc", false},
		{"empty value", "paid 500", "", false},
		{"only currency", "paid 500", "Rs.", false},
		{"two numbers pick second", "bal 100 paid 250.75", "250.75", true},
		{"trailing comma in input", "paid 500, bal 20", "500", true},
		{"comma list does not make number", "paid 5,00", "500", true}, // commas are grouping only
		{"two dots in value", "paid 1.2", "1.2.3", false},
		{"no input", "", "5", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := amountAppears(c.input, c.value); got != c.want {
				t.Errorf("amountAppears(%q, %q) = %v, want %v", c.input, c.value, got, c.want)
			}
		})
	}
}

func TestCanonNumber(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"1,23,456.50", "123456.5", true},
		{"0500", "500", true},
		{"0", "0", true},
		{"0.00", "0", true},
		{"10.100", "10.1", true},
		{".5", "0.5", true},
		{"5.", "5", true},
		{"", "", false},
		{",", "", false},
		{"1a", "", false},
		{"1.2.3", "", false},
		{"-5", "", false},
	}
	for _, c := range cases {
		got, ok := canonNumber(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("canonNumber(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestDateAppears(t *testing.T) {
	const iso = "2026-12-03"
	supported := []struct{ name, input string }{
		{"dd-mm-yy", "debited on 03-12-26 at atm"},
		{"dd/mm/yyyy", "debited on 03/12/2026"},
		{"dd.mm.yyyy", "debited on 03.12.2026"},
		{"d-m-yyyy", "debited on 3-12-2026"},
		{"dd-Mon-yy", "debited on 03-Dec-26"},
		{"dd-Mon-yyyy", "debited on 03-Dec-2026"},
		{"d Month yyyy", "debited on 3 December 2026"},
		{"d Mon yyyy lower", "debited on 3 dec 2026"},
		{"ordinal", "debited on 3rd December 2026"},
		{"Mon d, yyyy", "debited on Dec 3, 2026"},
		{"Month d yyyy", "debited on December 3 2026"},
		{"ISO", "debited on 2026-12-03"},
		{"ddMonyyyy", "debited on 03Dec2026"},
		{"ddMonyy", "debited on 03Dec26"},
		{"d/Mon/yyyy", "debited on 03/Dec/2026"},
	}
	for _, c := range supported {
		t.Run("supports "+c.name, func(t *testing.T) {
			if !dateAppears(c.input, iso) {
				t.Errorf("%q should support %s", c.input, iso)
			}
		})
	}
	unsupported := []struct{ name, input, value string }{
		{"no year dd-Mon", "debited on 03-Dec at atm", iso},
		{"no year d Month", "debited on 3 December", iso},
		{"no year Mon d", "debited on Dec 3", iso},
		{"no year dd-mm", "debited on 03-12", iso},
		{"day first not month first", "debited on 03-12-26", "2026-03-12"},
		{"different day", "debited on 03-12-26", "2026-12-04"},
		{"different year", "debited on 03-12-26", "2025-12-03"},
		{"invalid 31-02-2026 not a date", "debited on 31-02-2026", "2026-03-03"},
		{"invalid input vs iso value", "debited on 31-02-2026", "2026-02-31"},
		{"invalid month 13", "debited on 03-13-2026", "2026-03-13"},
		{"value not a date", "debited on 03-12-26", "yesterday"},
		{"empty value", "debited on 03-12-26", ""},
		{"no dates in input", "no dates here", iso},
	}
	for _, c := range unsupported {
		t.Run("rejects "+c.name, func(t *testing.T) {
			if dateAppears(c.input, c.value) {
				t.Errorf("%q must not support %q", c.input, c.value)
			}
		})
	}
	other := []struct {
		name, input, value string
		want               bool
	}{
		{"value in dd/mm/yyyy", "on 2026-12-03", "03/12/2026", true},
		{"value in dd-Mon-yy", "on 2026-12-03", "03-Dec-26", true},
		{"value literal in input", "on 03-12-26", "03-12-26", true},
		{"leap day", "on 29-02-2028", "2028-02-29", true},
		{"non leap 29 feb invalid", "on 29-02-2027", "2027-03-01", false},
		{"two-digit year 99 is 2099", "on 03-12-99", "2099-12-03", true},
		{"sept spelling", "on 3 Sept 2026", "2026-09-03", true},
		{"time after date", "on 03-12-2026 14:22:01", iso, true},
	}
	for _, c := range other {
		t.Run(c.name, func(t *testing.T) {
			if got := dateAppears(c.input, c.value); got != c.want {
				t.Errorf("dateAppears(%q, %q) = %v, want %v", c.input, c.value, got, c.want)
			}
		})
	}
}

func TestDatesIn(t *testing.T) {
	got := datesIn("a 03-12-26 b 2025-01-02 c 5 Jan 2024 d Feb 9, 2023 e 31-02-2026")
	if len(got) != 4 {
		t.Fatalf("got %d dates: %v", len(got), got)
	}
	want := []string{"2025-01-02", "2026-12-03", "2024-01-05", "2023-02-09"}
	for i, w := range want {
		if got[i].Format("2006-01-02") != w {
			t.Errorf("date %d = %s, want %s", i, got[i].Format("2006-01-02"), w)
		}
	}
}

func TestTextAppears(t *testing.T) {
	cases := []struct {
		name, input, value string
		want               bool
	}{
		{"exact", "Paid to Swiggy Instamart", "Swiggy", true},
		{"case insensitive", "PAID TO SWIGGY", "swiggy", true},
		{"whitespace runs", "Paid   to\n  Swiggy", "paid to swiggy", true},
		{"value whitespace runs", "Paid to Swiggy", "Paid   to\tSwiggy", true},
		{"value padded", "Paid to Swiggy", "  Swiggy  ", true},
		{"substring of word", "Swiggy", "wigg", true},
		{"absent", "Paid to Swiggy", "Zomato", false},
		{"empty value", "Paid to Swiggy", "", false},
		{"blank value", "Paid to Swiggy", "   ", false},
		{"unicode case", "ÉCLAIR shop", "éclair", true},
		{"order matters", "Paid to Swiggy", "swiggy paid", false},
		{"reference number", "UPI Ref 4096 0912 8734 ok", "4096 0912 8734", true},
		{"reference number wrong", "UPI Ref 409609128734", "4096 0912 8734", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := textAppears(c.input, c.value); got != c.want {
				t.Errorf("textAppears(%q, %q) = %v, want %v", c.input, c.value, got, c.want)
			}
		})
	}
}

func TestValueString(t *testing.T) {
	if valueString("a") != "a" || valueString(json.Number("1.50")) != "1.50" || valueString(true) != "true" {
		t.Error("valueString wrong")
	}
}

func TestCheckLiterals(t *testing.T) {
	input := "Rs.1,234.50 debited on 03-12-26 to Swiggy Ref 98765"
	ok := []literalField{
		{"$.amount", "amount", json.Number("1234.5")},
		{"$.amount2", "amount", "1234.50"},
		{"$.date", "date", "2026-12-03"},
		{"$.who", "text", "swiggy"},
		{"$.ref", "text", "98765"},
	}
	if err := checkLiterals(input, ok); err != nil {
		t.Fatal(err)
	}
	if err := checkLiterals(input, nil); err != nil {
		t.Fatal(err)
	}
	bad := []struct {
		l    literalField
		path string
	}{
		{literalField{"$.amount", "amount", json.Number("234.5")}, "$.amount"},
		{literalField{"$.tx.date", "date", "2026-12-04"}, "$.tx.date"},
		{literalField{"$.items[2].who", "text", "Zomato"}, "$.items[2].who"},
		{literalField{"$.ref", "text", "98766"}, "$.ref"},
	}
	for _, b := range bad {
		err := checkLiterals(input, []literalField{ok[0], b.l})
		if err == nil {
			t.Errorf("%v: want error", b.l)
			continue
		}
		if !strings.Contains(err.Error(), b.path) || !strings.Contains(err.Error(), b.l.kind) {
			t.Errorf("error %q should mention path %s and kind %s", err, b.path, b.l.kind)
		}
	}
	// the first failing literal is reported
	err := checkLiterals(input, []literalField{
		{"$.first", "text", "nope"}, {"$.second", "text", "nada"}})
	if err == nil || !strings.Contains(err.Error(), "$.first") {
		t.Errorf("want first failure, got %v", err)
	}
}
