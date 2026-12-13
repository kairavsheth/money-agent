package gmail

import "testing"

func TestMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, addr string
		want          bool
	}{
		{"hdfcbank.net", "alerts@hdfcbank.net", true},
		{"@hdfcbank.net", "alerts@mail.hdfcbank.net", true},
		{"hdfcbank.net", "alerts@nothdfcbank.net", false},
		{"alerts@hdfcbank.net", "alerts@hdfcbank.net", true},
		{"alerts@hdfcbank.net", "news@hdfcbank.net", false},
		{"", "a@b.c", false},
	} {
		if got := Matches(c.pattern, c.addr); got != c.want {
			t.Errorf("Matches(%q, %q) = %v", c.pattern, c.addr, got)
		}
	}
}

func TestFirstPass(t *testing.T) {
	rules := Rules{Always: []string{"tickets@events.example"}, Never: []string{"spammybank.com"}, Registry: []string{"mybank.example"}}
	for _, c := range []struct {
		name    string
		h       Header
		keep    bool
		kind    string
		decided bool
	}{
		{"bank alert", Header{From: "HDFC Bank <alerts@hdfcbank.net>", Subject: "You have done a UPI txn. Check details!"}, true, "alert", true},
		{"never rule wins", Header{From: "x@spammybank.com", Subject: "Rs 500 debited"}, false, "", true},
		{"always rule", Header{From: "tickets@events.example", Subject: "See you Saturday"}, true, "other", true},
		{"registry sender", Header{From: "noreply@mail.mybank.example", Subject: "Important update"}, true, "other", true},
		{"order", Header{From: "Amazon.in <auto-confirm@amazon.in>", Subject: "Your Amazon.in order #403-123 has shipped"}, true, "other", true},
		{"health claim", Header{From: "Medi Assist <claims@tpa.example>", Subject: "Claim No XX4471: documents required"}, true, "other", true},
		{"cashless", Header{From: "noreply@insurer.example", Subject: "Cashless request approved at City Hospital"}, true, "other", true},
		{"booking", Header{From: "bookings@airline.example", Subject: "Your e-ticket, PNR ABC123"}, true, "other", true},
		{"promotions skipped", Header{From: "deals@shop.example", Subject: "Order now: 50% off", Labels: []string{"CATEGORY_PROMOTIONS"}}, false, "", true},
		{"bank promo with alert words kept", Header{From: "alerts@hdfcbank.net", Subject: "Rs 499 debited for subscription", Labels: []string{"CATEGORY_PROMOTIONS"}}, true, "alert", true},
		{"social skipped", Header{From: "notify@social.example", Subject: "Payment from a friend?", Labels: []string{"CATEGORY_SOCIAL"}}, false, "", true},
		{"sent skipped", Header{From: "me@gmail.com", Subject: "invoice", Labels: []string{"SENT"}}, false, "", true},
		{"personal", Header{From: "Friend <friend@gmail.com>", Subject: "Dinner on Friday?"}, false, "", true},
		{"personal about money", Header{From: "friend@gmail.com", Subject: "Paid you back for the tickets"}, true, "other", true},
		{"undecided", Header{From: "news@newsletter.example", Subject: "This week in tech"}, false, "", false},
		{"finance marketing undecided", Header{From: "offers@icicibank.com", Subject: "A pre-approved offer for you"}, false, "", false},
		{"too large", Header{From: "alerts@hdfcbank.net", Subject: "Statement", SizeBytes: 40 << 20}, false, "", true},
	} {
		v, ok := FirstPass(c.h, rules)
		if ok != c.decided || v.Keep != c.keep || (c.keep && v.Kind != c.kind) {
			t.Errorf("%s: got %+v decided=%v", c.name, v, ok)
		}
	}
}

func TestRecipient(t *testing.T) {
	kairav, dad, linker := int64(1), int64(2), int64(3)
	aliases := map[string]int64{"kairav.bank@family.example": kairav, "dad.bank@family.example": dad}
	// The family account's mail goes to whoever its alias names, plus tags included.
	if m, sh := Recipient(aliases, []string{"Dad <Dad.Bank@family.example>"}, nil, true, linker); m != dad || sh {
		t.Fatalf("alias: %d %v", m, sh)
	}
	if m, sh := Recipient(aliases, []string{"x@y.example", "kairav.bank+hdfc@family.example"}, nil, true, linker); m != kairav || sh {
		t.Fatalf("plus alias: %d %v", m, sh)
	}
	// No alias: a shared mailbox's mail is the household's, filed under whoever linked it.
	if m, sh := Recipient(aliases, []string{"subs@family.example"}, nil, true, linker); m != linker || !sh {
		t.Fatalf("shared: %d %v", m, sh)
	}
	// A personal mailbox's mail is its member's.
	if m, sh := Recipient(nil, []string{"kairav@gmail.com"}, &kairav, false, linker); m != kairav || sh {
		t.Fatalf("personal: %d %v", m, sh)
	}
}
