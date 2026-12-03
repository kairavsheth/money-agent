package upi

import (
	"net/url"
	"strings"
	"testing"
)

func TestLink(t *testing.T) {
	cases := []struct {
		name             string
		vpa, payee, note string
		paise            int64
		want             string
	}{
		{"full", "priya.s@okhdfc", "Priya Shah", "Goa trip settle", 12345,
			"upi://pay?pa=priya.s@okhdfc&pn=Priya%20Shah&am=123.45&cu=INR&tn=Goa%20trip%20settle"},
		{"whole rupees keep two decimals", "rohan@ybl", "Rohan", "", 200000,
			"upi://pay?pa=rohan@ybl&pn=Rohan&am=2000.00&cu=INR"},
		{"paise below a rupee", "rohan@ybl", "", "", 5, "upi://pay?pa=rohan@ybl&am=0.05&cu=INR"},
		{"no amount: the payer types it", "Rohan@YBL ", "Rohan", "", 0, "upi://pay?pa=rohan@ybl&pn=Rohan&cu=INR"},
		{"reserved characters are escaped", "a-b_c@paytm", "A&B = C+D", "50% off? #1/2", 100,
			"upi://pay?pa=a-b_c@paytm&pn=A%26B%20%3D%20C%2BD&am=1.00&cu=INR&tn=50%25%20off%3F%20%231%2F2"},
		{"unicode is UTF-8 percent-encoded", "priya@okaxis", "प्रिया", "", 100,
			"upi://pay?pa=priya@okaxis&pn=%E0%A4%AA%E0%A5%8D%E0%A4%B0%E0%A4%BF%E0%A4%AF%E0%A4%BE&am=1.00&cu=INR"},
		{"note is cut to 50 characters", "x@upi", "", strings.Repeat("ab ", 30), 100,
			"upi://pay?pa=x@upi&am=1.00&cu=INR&tn=" + strings.ReplaceAll(strings.TrimSpace(strings.Repeat("ab ", 30)[:50]), " ", "%20")},
		{"not a VPA", "priya", "Priya", "", 100, ""},
		{"two @", "a@b@c", "", "", 100, ""},
		{"PSP must start with a letter", "a@1bank", "", "", 100, ""},
		{"spaces inside", "pri ya@ok", "", "", 100, ""},
		{"negative amount", "x@upi", "", "", -1, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Link(tc.vpa, tc.payee, tc.paise, tc.note)
			if got != tc.want {
				t.Fatalf("Link =\n %s\nwant\n %s", got, tc.want)
			}
			if got == "" {
				return
			}
			if strings.Contains(got, "+") {
				t.Fatalf("link encodes something as +: %s", got)
			}
			// Round-trips through a standard parser.
			u, err := url.Parse(got)
			if err != nil || u.Scheme != "upi" || u.Host != "pay" {
				t.Fatalf("parse: %v %+v", err, u)
			}
			q := u.Query()
			if q.Get("pa") != NormalizeVPA(tc.vpa) || q.Get("cu") != "INR" || q.Get("pn") != strings.TrimSpace(tc.payee) {
				t.Fatalf("query: %v", q)
			}
		})
	}
}

func TestValidVPA(t *testing.T) {
	for _, v := range []string{"priya.s@okhdfc", "9876543210@ybl", "a@upi", "shop-12_x@ok.axis"} {
		if !ValidVPA(v) {
			t.Errorf("%q should be valid", v)
		}
	}
	for _, v := range []string{"", "@ybl", "priya@", "priya@y", ".a@ybl", "priya@ybl.", "a b@ybl"} {
		if ValidVPA(v) {
			t.Errorf("%q should be invalid", v)
		}
	}
}
