package drafts

import (
	"strings"
	"testing"
	"time"
)

func TestWrite(t *testing.T) {
	on := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	d, ok := Write(DisputeCharge, Facts{Who: "Zomato", AmountPaise: 799_00, On: on, Count: 2, Why: ChargedTwice,
		Account: "HDFC Bank card ending 4417", Signer: "Kairav"})
	if !ok || d.Label != "Email Zomato" || d.Subject != "Charged twice: please refund the extra charge" {
		t.Fatalf("%+v", d)
	}
	for _, w := range []string{"Hello Zomato", "₹799 on 6 December 2026 from my HDFC Bank card ending 4417", "Please refund ₹799", "ARN", "Thank you,\nKairav"} {
		if !strings.Contains(d.Body, w) {
			t.Errorf("dispute body lacks %q:\n%s", w, d.Body)
		}
	}
	d, _ = Write(DisputeCharge, Facts{Who: "Chaipoint", AmountPaise: 1200_00, BackPaise: 1000_00, Why: Overcharged})
	if d.Subject != "Overcharged: please refund ₹1,000" || !strings.Contains(d.Body, "₹1,000 above") {
		t.Fatalf("%+v", d)
	}
	d, _ = Write(ReportUnauthorised, Facts{Who: "HDFC Bank", AmountPaise: 6000_00, On: on})
	if d.Label != "Email HDFC Bank" || !strings.Contains(d.Body, "did not make or authorise") || len(d.Steps) != 3 {
		t.Fatalf("%+v", d)
	}
	d, _ = Write(CancelSubscription, Facts{Who: "Netflix", AmountPaise: 649_00, On: on})
	if !strings.Contains(d.Body, "The last charge was ₹649 on 6 December 2026") {
		t.Fatal(d.Body)
	}
	d, _ = Write(RequestStatement, Facts{Who: "HDFC Bank", Account: "HDFC Bank account ending 1234", Since: on})
	if !strings.Contains(d.Body, "statement of my HDFC Bank account ending 1234 from 6 December 2026 to date") {
		t.Fatal(d.Body)
	}
	d, _ = Write(ChaseOrder, Facts{Who: "Amazon", Ref: "408-1", Item: "Phone Case", AmountPaise: 999_00, On: on})
	if d.Subject != "Order not delivered: order 408-1" || !strings.Contains(d.Body, "My order 408-1 (Phone Case) placed on 6 December 2026, for which I paid ₹999, has not") {
		t.Fatal(d.Body)
	}
	d, _ = Write(ReturnRequest, Facts{Who: "Amazon", Until: on})
	if !strings.Contains(d.Body, "return window, which ends on 6 December 2026") {
		t.Fatal(d.Body)
	}
	d, _ = Write(WarrantyClaim, Facts{Who: "Flipkart", Item: "Mixer", Until: on})
	if d.Label != "Claim warranty" || d.Subject != "Warranty claim: Mixer" {
		t.Fatalf("%+v", d)
	}
	if _, ok := Write("nope", Facts{}); ok {
		t.Fatal("unknown kind")
	}
}

func TestPick(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"Amazon.in <auto-confirm@amazon.in>", "shipment-tracking@amazon.in"}, ""},
		{[]string{"Swiggy <noreply@swiggy.in>", "Swiggy Care <care@swiggy.in>"}, "care@swiggy.in"},
		{[]string{"Netflix <info@account.netflix.com>", "Netflix Help <help@netflix.com>"}, "help@netflix.com"},
		{[]string{"Shop <orders@shop.in>"}, "orders@shop.in"},
		{[]string{"HDFC Bank InstaAlerts <alerts@hdfcbank.net>"}, ""},
	}
	for _, c := range cases {
		if got := pick(c.in); got != c.want {
			t.Errorf("pick(%v) = %q, want %q", c.in, got, c.want)
		}
	}
	if w := Words("HDFC Bank Ltd"); len(w) != 1 || w[0] != "hdfc" {
		t.Fatal(w)
	}
}
