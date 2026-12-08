package cardpay

import "testing"

func TestLooks(t *testing.T) {
	yes := [][]string{
		{"", "DEAR HDFCBANK CARDMEMBER, PAYMENT OF Rs. 6942.00 RECEIVED TOWARDS YOUR CREDIT CARD ENDING WITH XX50 ON 7-12-2026."},
		{"", "HDFC Bank Cardmember, Payment of Rs 6942 was credited to your card ending XX50 on 07/DEC/2026."},
		{"Credit Card Bill Payment", ""},
		{"PAYMENT RECEIVED - THANK YOU"},
		{"BBPS PAYMENT RECEIVED"},
		{"NEFT PAYMENT"},
		{"IMPS PMT RECD"},
		{"AUTOPAY THANK YOU"},
		{"Thank you for your payment of Rs 5,000 towards your ICICI Bank Credit Card XX12"},
		{"PAYMENT VIA UPI"},
	}
	for _, tc := range yes {
		if !Looks(tc...) {
			t.Errorf("Looks(%q) = false, want true", tc)
		}
	}
	no := [][]string{
		{"AMAZON REFUND"},
		{"Refund of Rs 499 credited to your HDFC Bank Credit Card XX50 from Amazon"},
		{"CASHBACK CREDIT"},
		{"Swiggy", "Rs 300 credited to your card XX50 by Swiggy"},
		{"FUEL SURCHARGE WAIVER"},
		{"", ""},
		{"Payment reversal for txn at FLIPKART"},
	}
	for _, tc := range no {
		if Looks(tc...) {
			t.Errorf("Looks(%q) = true, want false", tc)
		}
	}
}
