package secrets

import (
	"strings"
	"time"
	"unicode"
)

// Statement passwords. The email that carries a statement says how its password is formed ("your
// date of birth in DDMMYYYY format", "first four letters of your name followed by DDMM", "your PAN in
// capitals", "last five digits of your registered mobile number and DOB as DDMMYY"). Passwords
// builds every common pattern from each identity and puts the ones the hint describes first, so the
// right one is usually tried first and an unhelpful hint still finds it.

type candidate struct {
	pw   string
	tags []string // hint words that describe this pattern
}

func patterns(id Identity) []candidate {
	var out []candidate
	add := func(pw string, tags ...string) {
		if pw != "" {
			out = append(out, candidate{pw, tags})
		}
	}
	var dob time.Time
	hasDOB := false
	if id.DOB != "" {
		if t, err := time.Parse("2006-01-02", id.DOB); err == nil {
			dob, hasDOB = t, true
		}
	}
	name4 := ""
	if first := strings.Fields(id.LegalName); len(first) > 0 {
		var letters []rune
		for _, r := range strings.Join(strings.Fields(id.LegalName), "") {
			if unicode.IsLetter(r) {
				letters = append(letters, r)
			}
		}
		if len(letters) >= 4 {
			name4 = string(letters[:4])
		}
	}
	if hasDOB {
		ddmmyyyy, ddmmyy, ddmm := dob.Format("02012006"), dob.Format("020106"), dob.Format("0201")
		add(ddmmyyyy, "dob", "ddmmyyyy")
		add(ddmmyy, "dob", "ddmmyy")
		add(ddmm, "dob", "ddmm", "only")
		add(dob.Format("02-01-2006"), "dob", "dd-mm-yyyy")
		add(dob.Format("02/01/2006"), "dob", "dd/mm/yyyy")
		add(dob.Format("20060102"), "dob", "yyyymmdd")
		if name4 != "" {
			add(strings.ToUpper(name4)+ddmm, "name", "dob", "ddmm", "capital")
			add(strings.ToLower(name4)+ddmm, "name", "dob", "ddmm", "small")
			add(strings.ToUpper(name4)+ddmmyyyy, "name", "dob", "ddmmyyyy", "capital")
			add(strings.ToLower(name4)+ddmmyyyy, "name", "dob", "ddmmyyyy", "small")
		}
		if m := id.Mobile; len(m) >= 5 {
			add(m[len(m)-5:]+ddmmyy, "mobile", "dob", "ddmmyy", "five")
			add(m[len(m)-4:]+ddmm, "mobile", "dob", "ddmm", "four")
			add(ddmm+m[len(m)-4:], "dob", "ddmm", "mobile", "four")
		}
		if id.PAN != "" {
			add(id.PAN+ddmmyyyy, "pan", "dob", "ddmmyyyy")
			add(strings.ToLower(id.PAN)+ddmmyyyy, "pan", "dob", "ddmmyyyy", "small")
		}
	}
	if id.PAN != "" {
		add(id.PAN, "pan", "only", "capital")
		add(strings.ToLower(id.PAN), "pan", "only", "small")
	}
	if m := id.Mobile; len(m) == 10 {
		add(m, "mobile", "only")
	}
	// A bank's customer ID on its own (HDFC's account statements), tagged with the bank's first word
	// so a hint or sender naming the bank puts its ID first.
	for _, c := range id.CustomerIDs {
		bank := ""
		if f := strings.Fields(strings.ToLower(c.Bank)); len(f) > 0 {
			bank = "bank:" + f[0]
		}
		add(c.ID, "customer", "only", bank)
	}
	return out
}

// hintTags reads which pattern words the email's hint uses.
func hintTags(hint string) map[string]bool {
	h := strings.ToLower(hint)
	squashed := strings.NewReplacer(" ", "", "-", "", "/", "", ".", "").Replace(h)
	has := map[string]bool{}
	for tag, words := range map[string][]string{
		"dob":        {"birth", "dob", "d.o.b", "ddmm", "dd-mm", "dd/mm"},
		"pan":        {"pan"},
		"name":       {"name", "letters"},
		"mobile":     {"mobile", "phone", "contact number"},
		"customer":   {"customer id", "cust id", "customer number", "customer no", "customer identification", "crn", "cif"},
		"capital":    {"capital", "upper"},
		"small":      {"small", "lower"},
		"five":       {"five", "5 digits", "last 5"},
		"four":       {"last four", "last 4"},
		"only":       {"only"},
		"yyyymmdd":   {"yyyymmdd"},
		"dd-mm-yyyy": {"dd-mm-yyyy"},
		"dd/mm/yyyy": {"dd/mm/yyyy"},
	} {
		for _, w := range words {
			if strings.Contains(h, w) {
				has[tag] = true
			}
		}
	}
	switch {
	case strings.Contains(squashed, "ddmmyyyy"):
		has["ddmmyyyy"] = true
	case strings.Contains(squashed, "ddmmyy"):
		has["ddmmyy"] = true
	case strings.Contains(squashed, "ddmm"):
		has["ddmm"] = true
	}
	return has
}

// Passwords lists the passwords to try on a statement, most likely first: patterns the hint
// describes before the rest, each identity's in turn (the importing member first). No duplicates.
// The hint may carry the sender's address too, so a bank's customer ID comes first on its mail.
func Passwords(hint string, ids ...Identity) []string {
	has := hintTags(hint)
	low := strings.ToLower(hint)
	type scored struct {
		pw    string
		score int
	}
	var all []scored
	for _, id := range ids {
		for _, c := range patterns(id) {
			s := 0
			for _, t := range c.tags {
				if t == "" {
					continue
				}
				if bank, ok := strings.CutPrefix(t, "bank:"); ok {
					// The hint (with the sender's address) names the bank: "hdfc" in "hdfcbank.net".
					if len(bank) >= 3 && strings.Contains(low, bank) {
						s++
					}
					continue
				}
				if has[t] {
					s++
				} else if t == "name" || t == "pan" || t == "mobile" || t == "dob" || t == "customer" {
					s -= 2 // the hint would have named it
				}
			}
			all = append(all, scored{c.pw, s})
		}
	}
	// Stable: ties keep identity order, then pattern order.
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].score > all[j-1].score; j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range all {
		if !seen[s.pw] {
			seen[s.pw] = true
			out = append(out, s.pw)
		}
	}
	return out
}
