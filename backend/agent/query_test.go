package agent

import (
	"strings"
	"testing"
	"time"
)

func day(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02", s, IST)
	if err != nil {
		panic(err)
	}
	return t
}

func spend(id int64, d, what, cat string, paise int64) Txn {
	return Txn{EntryID: id, Date: day(d), Narration: what, Category: "Expenses:" + cat, Account: "Assets:Bank:Synthetic-2210",
		Kind: "spend", AmountPaise: paise, Member: "Kairav"}
}

var sample = []Txn{
	spend(1, "2026-11-03", "UPI/SWIGGY/1111", "Food:Dining", 450_00),
	spend(2, "2026-11-10", "Swiggy order", "Food:Dining", 550_00),
	spend(3, "2026-11-12", "BigBasket", "Food:Groceries", 2100_00),
	spend(4, "2026-12-02", "UPI/SWIGGY/2222", "Food:Dining", 300_00),
	spend(5, "2026-12-03", "Uber trip", "Transport", 320_00),
	{EntryID: 6, Date: day("2026-12-04"), Narration: "Swiggy refund", Category: "Expenses:Food:Dining", Kind: "refund", AmountPaise: 100_00},
	{EntryID: 7, Date: day("2026-12-04"), Narration: "Salary", Category: "Income:Salary", Kind: "income", AmountPaise: 90000_00},
	{EntryID: 8, Date: day("2026-12-05"), Narration: "To savings", Kind: "transfer", AmountPaise: 5000_00},
}

func TestMerchant(t *testing.T) {
	for in, want := range map[string]string{
		"UPI/SWIGGY/402912345678": "swiggy",
		"Swiggy order":            "swiggy",
		"POS 4417 AMAZON PAY":     "amazon",
		"NEFT-HDFC0001-Priya":     "hdfc0001",
		"Paid to Rohan":           "rohan",
	} {
		if got := Merchant(in); got != want {
			t.Errorf("Merchant(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSummarizeTakesRefundsOffAndGroups(t *testing.T) {
	s := Summarize(sample, Filter{}, day("2026-12-01"), day("2026-12-08"), "category", 0)
	// 300 + 320 - 100 refund; income and transfers are not spending.
	if s.Total != "₹520" || s.Count != 3 || s.Days != 7 || s.PerDay != "₹74.28" {
		t.Fatalf("%+v", s)
	}
	if len(s.Groups) != 2 || s.Groups[0].Key != "Transport" || s.Groups[0].Total != "₹320" || s.Groups[1].Total != "₹200" {
		t.Fatalf("groups %+v", s.Groups)
	}
	m := Summarize(sample, Filter{Text: "swiggy"}, day("2026-11-01"), day("2026-12-08"), "month", 0)
	if m.Total != "₹1,200" || len(m.Groups) != 2 || m.Groups[0].Key != "2026-11" || m.Groups[0].Total != "₹1,000" {
		t.Fatalf("by month %+v", m)
	}
	inc := Summarize(sample, Filter{Kind: "income"}, day("2026-12-01"), day("2026-12-08"), "", 0)
	if inc.Total != "₹90,000" {
		t.Fatalf("income %+v", inc)
	}
}

func TestCompareAndFind(t *testing.T) {
	c := Compare(sample, Filter{}, day("2026-11-01"), day("2026-12-01"), day("2026-12-01"), day("2026-12-08"), "category", 0)
	if c.TotalA != "₹3,100" || c.TotalB != "₹520" || c.Change != "-₹2,580" || c.Pct != "-83%" {
		t.Fatalf("%+v", c)
	}
	if c.Lines[0].Key != "Food · Groceries" || c.Lines[0].Change != "-₹2,100" {
		t.Fatalf("lines %+v", c.Lines)
	}
	f := Find(sample, Filter{MinRupees: 400}, day("2026-11-01"), day("2026-12-08"), "largest", 2)
	if f.Count != 5 || f.Showing != 2 || f.Rows[0].EntryID != 7 || f.Rows[1].EntryID != 8 {
		t.Fatalf("%+v", f)
	}
	if _, _, err := (Filter{From: "2026-12-09", To: "2026-12-01"}).window(day("2026-12-07")); err == nil {
		t.Fatal("from after to accepted")
	}
}

func TestDetect(t *testing.T) {
	txns := []Txn{
		// Netflix monthly at ₹649, now ₹799.
		spend(10, "2026-09-05", "NETFLIX.COM", "Entertainment", 649_00),
		spend(11, "2026-10-05", "NETFLIX.COM", "Entertainment", 649_00),
		spend(12, "2026-11-05", "NETFLIX.COM", "Entertainment", 649_00),
		spend(13, "2026-12-05", "NETFLIX.COM", "Entertainment", 799_00),
		// Uber charged twice the same amount a day apart.
		spend(20, "2026-12-03", "UBER TRIP", "Transport", 320_00),
		spend(21, "2026-12-04", "UBER TRIP", "Transport", 320_00),
		// Swiggy is usually about ₹400; ₹2,400 is not.
		spend(30, "2026-10-01", "SWIGGY", "Food:Dining", 400_00),
		spend(31, "2026-10-15", "SWIGGY", "Food:Dining", 380_00),
		spend(32, "2026-11-01", "SWIGGY", "Food:Dining", 420_00),
		spend(33, "2026-12-06", "SWIGGY", "Food:Dining", 2400_00),
		// A first payment of ₹18,000 to someone new.
		spend(40, "2026-12-06", "Croma Electronics", "Shopping", 18000_00),
	}
	got := Detect(txns, day("2026-12-01"), day("2026-12-07"))
	var lines []string
	for _, f := range got {
		lines = append(lines, f.Kind+" | "+f.Summary)
	}
	want := []string{
		"new_merchant_large | ₹18,000 on 6 Dec at Croma Electronics, a payee with no earlier payments in the records",
		"possible_duplicate | ₹320 to uber twice: 4 Dec and 3 Dec",
		"price_change | netflix.com's monthly charge went up from ₹649 to ₹799 on 5 Dec",
		"unusual_amount | ₹2,400 to swiggy on 6 Dec; usually ₹400 (3 earlier payments)",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestDetectPace(t *testing.T) {
	var txns []Txn
	id := int64(1)
	for _, m := range []string{"2026-09-10", "2026-10-10", "2026-11-10"} {
		txns = append(txns, spend(id, m, "Big Bazaar", "Groceries", 6000_00))
		id++
	}
	txns = append(txns, spend(id, "2026-12-03", "Big Bazaar", "Groceries", 5000_00), spend(id+1, "2026-12-09", "Big Bazaar", "Groceries", 3000_00))
	f := pace(txns, day("2026-12-10"))
	// ₹8,000 by the 10th of a 31-day month: on course for ₹24,800 against ₹6,000.
	if len(f) != 1 || f[0].Summary != "Groceries: ₹8,000 so far this month, on course for ₹24,800 against a usual ₹6,000 a month" {
		t.Fatalf("%+v", f)
	}
	if pace(txns, day("2026-12-05")) != nil {
		t.Fatal("pace before the 8th")
	}
}

func TestCheckFigures(t *testing.T) {
	tools := `{"total":"₹1,24,000","rows":[{"entry_id":42,"amount":"₹450"}]}`
	if err := checkFigures("You spent ₹1,24,000, including ₹450 at Swiggy.", tools); err != nil {
		t.Fatal(err)
	}
	if err := checkFigures("About ₹1,25,000.", tools); err == nil || !strings.Contains(err.Error(), "₹1,25,000") {
		t.Fatalf("invented figure passed: %v", err)
	}
	if err := checkFigures("You said ₹500 was for lunch.", tools, "I paid ₹500 for lunch"); err != nil {
		t.Fatalf("the member's own figure: %v", err)
	}
	if err := checkEntries([]int64{42}, tools); err != nil {
		t.Fatal(err)
	}
	if err := checkEntries([]int64{4}, tools); err == nil {
		t.Fatal("entry 4 is not in the tools (42 is)")
	}
}
