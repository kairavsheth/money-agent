package orders

import "testing"

func TestMerchant(t *testing.T) {
	for in, want := range map[string]string{
		"Amazon.in <auto-confirm@amazon.in>": "amazon",
		"noreply@swiggy.in":                  "swiggy",
		"orders@mail.flipkart.com":           "flipkart",
		"no-reply@bundl.in":                  "swiggy",
		"bookings@makemytrip.com":            "makemytrip",
		"":                                   "",
	} {
		if got := Merchant(in); got != want {
			t.Errorf("Merchant(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRead(t *testing.T) {
	cases := []struct {
		subject, text string
		paise         int64
		ref           string
	}{
		{"Your Amazon.in order", "Order ID 408-1234567-7654321\nItem Subtotal: ₹2,350.00\nOrder Total: ₹2,499.00", 249900, "408-1234567-7654321"},
		{"Your Swiggy order was delivered", "Order No: 1712345678\nItem total ₹ 410\nGrand Total Rs. 456.50", 45650, "1712345678"},
		{"Invoice for your bill", "Invoice No. INV/2026/0042\nAmount Payable: INR 1,180.00", 118000, "INV/2026/0042"},
		{"Big sale this weekend", "Up to 70% off. Shop now", 0, ""},
	}
	for _, c := range cases {
		o := Read("x@shop.in", c.subject, c.text)
		if o.AmountPaise != c.paise || o.Ref != c.ref {
			t.Errorf("Read(%q) = %+v, want %d %q", c.subject, o, c.paise, c.ref)
		}
	}
}
