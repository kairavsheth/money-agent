package cardstmt

import (
	"testing"
	"time"
)

var recv = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

func p(v int64) *int64 { return &v }

func TestReadStatements(t *testing.T) {
	cases := []struct {
		name, text       string
		inst, last4, due string
		total, min       *int64
	}{
		{"hdfc", "Statement for HDFC Bank Credit Card ending XX1234 has been generated. Total Amt Due: Rs.12,345.67, Min Amt Due: Rs.620.00. Pay by 05-Jan-2027.",
			"HDFC Bank", "1234", "2027-01-05", p(1234567), p(62000)},
		{"icici", "ICICI Bank Credit Card XX5678 Statement is sent to your email. Total amount due: INR 5,432.10; Minimum amount due: INR 270.00; Due date: 15-JAN-27.",
			"ICICI Bank", "5678", "2027-01-15", p(543210), p(27000)},
		{"sbi", "Your SBI Card statement for card ending 4321 dated 18/12/2026: Total Amt Due Rs.9,876; Min Amt Due Rs.494; Payment Due Date 07/01/2027.",
			"SBI Card", "4321", "2027-01-07", p(987600), p(49400)},
		{"axis reminder", "Payment of INR 3,210.50 towards your Axis Bank Credit Card XX9999 is due on 12-01-2027. Minimum amount due is INR 160.00.",
			"Axis Bank", "9999", "2027-01-12", p(321050), p(16000)},
		{"email table", "Your Kotak Credit Card Statement for December 2026\n\nCard number XX2468\nTotal Amount Due : Rs. 45,000.00\nMinimum Amount Due : Rs. 2,250.00\nPayment Due Date : 8 January, 2027",
			"Kotak", "2468", "2027-01-08", p(4500000), p(225000)},
	}
	for _, c := range cases {
		n, ok := Read(c.text, "", recv)
		if !ok || n.Statement == nil {
			t.Fatalf("%s: not read: %+v", c.name, n)
		}
		s := n.Statement
		if n.Institution != c.inst || n.Last4 != c.last4 || s.DueDate == nil || s.DueDate.Format("2006-01-02") != c.due {
			t.Errorf("%s: got %q %q %v", c.name, n.Institution, n.Last4, s.DueDate)
		}
		if (s.TotalPaise == nil) != (c.total == nil) || (s.TotalPaise != nil && *s.TotalPaise != *c.total) {
			t.Errorf("%s: total %v", c.name, s.TotalPaise)
		}
		if (s.MinimumPaise == nil) != (c.min == nil) || (s.MinimumPaise != nil && *s.MinimumPaise != *c.min) {
			t.Errorf("%s: min %v", c.name, s.MinimumPaise)
		}
	}
}

func TestReadPoints(t *testing.T) {
	n, ok := Read("Dear Customer, 1,250 Reward Points on your HDFC Bank Credit Card XX1234 will expire on 31-Dec-2026. Redeem now at smartbuy.", "", recv)
	if !ok || n.Points == nil || *n.Points.Expiring != 1250 || n.Points.ExpiresOn.Format("2006-01-02") != "2026-12-31" {
		t.Fatalf("hdfc points: %+v", n.Points)
	}
	n, ok = Read("SBI Card XX4321: Reward Points balance: 4,560. Points expiring by 31-Jan-27: 800.", "", recv)
	if !ok || n.Points == nil || *n.Points.Balance != 4560 || *n.Points.Expiring != 800 || n.Points.ExpiresOn.Format("2006-01-02") != "2027-01-31" {
		t.Fatalf("sbi points: %+v", n.Points)
	}
}

func TestNotNotices(t *testing.T) {
	for _, s := range []string{
		"Rs.1,200.00 spent on HDFC Bank Credit Card XX1234 at AMAZON on 2026-12-19. Avl Lmt: Rs 50,000",
		"Payment of Rs 12,345.67 received towards your HDFC Bank Credit Card XX1234. Thank you.",
		"Your electricity bill of Rs 2,300 is due on 05-01-2027.",
		"Get 10X reward points on dining this weekend with your credit card!",
		"Your Credit Card XX1234 payment is due soon. Pay now to avoid charges.",
	} {
		if n, ok := Read(s, "", recv); ok {
			t.Errorf("read %q as %+v", s, n)
		}
	}
}
