package capture

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// knownMerchants maps well-known Indian merchants to a starter category (ledger.StarterCategories),
// so a first payment to Swiggy or an ice-cream parlour comes with a category already guessed and
// the member is asked only for context. Merchant memory (what the household confirmed) always wins.
// brands match anywhere in the squashed name or UPI ID; words match whole words only. Brands whose
// spend could be anything (Amazon, Flipkart, Paytm) are left out on purpose.
var knownMerchants = []struct {
	cat    string
	brands []string
	words  []string
}{
	{"Expenses:Food:Delivery", []string{"swiggy", "zomato", "bundltechnologies", "eatsure", "eatclub"}, nil},
	{"Expenses:Food:Groceries", []string{"blinkit", "grofers", "zepto", "kiranakart", "bigbasket", "instamart", "dmart",
		"avenuesupermarts", "jiomart", "naturesbasket", "milkbasket", "countrydelight", "licious", "freshtohome"},
		[]string{"grocery", "groceries", "supermarket", "kirana", "provision", "provisions", "vegetables", "fruits", "dairy"}},
	{"Expenses:Food:Dining", []string{"starbucks", "dominos", "mcdonald", "burgerking", "pizzahut", "kfc", "subway",
		"baskinrobbins", "naturalsicecream", "havmor", "kwalitywalls", "creambell", "chaayos", "chaipoint",
		"thirdwave", "bluetokai", "haldiram", "bikanervala", "barbequenation", "wowmomo", "theobroma"},
		[]string{"icecream", "ice cream", "gelato", "kulfi", "cafe", "coffee", "restaurant", "restro", "dhaba", "bakery",
			"bakers", "sweets", "mithai", "juice", "canteen", "eatery", "biryani", "pizza", "chai", "tea stall"}},
	{"Expenses:Transport:Cabs", []string{"uber", "rapido", "olacabs", "anitechnologies", "blusmart", "meru"}, []string{"ola"}},
	{"Expenses:Transport:Fuel", []string{"indianoil", "iocl", "hpcl", "hindustanpetroleum", "bpcl", "bharatpetroleum",
		"shellindia", "nayaraenergy", "jiobp"}, []string{"petrol", "fuel", "fuels", "filling station", "petroleum", "cng"}},
	{"Expenses:Transport:Public", []string{"irctc", "dmrc", "mmrcl", "bmrcl", "fastag"}, []string{"metro", "toll", "parking"}},
	{"Expenses:Travel:Tickets", []string{"makemytrip", "goibibo", "cleartrip", "easemytrip", "ixigo", "redbus",
		"indigo", "interglobe", "airindia", "akasaair", "spicejet", "smartbuy"}, nil},
	{"Expenses:Travel:Stay", []string{"oyo", "airbnb", "booking.com", "agoda", "treebo", "fabhotels"}, []string{"hotel", "resort"}},
	{"Expenses:Entertainment:Subscriptions", []string{"netflix", "spotify", "hotstar", "jiocinema", "sonyliv", "zee5",
		"youtubepremium", "primevideo", "applemedia", "itunes"}, nil},
	{"Expenses:Entertainment:Outings", []string{"bookmyshow", "pvr", "inox", "cinepolis"}, []string{"cinema", "cinemas"}},
	{"Expenses:Utilities:Mobile-Internet", []string{"airtel", "bhartiairtel", "jio", "reliancejio", "vodafone", "actfibernet",
		"tatasky", "tataplay", "hathway"}, []string{"broadband", "recharge"}},
	{"Expenses:Utilities:Electricity", []string{"bescom", "msedcl", "mahadiscom", "tatapower", "adanielectricity",
		"bsesrajdhani", "bsesyamuna", "tpddl", "cesc", "torrentpower", "tneb", "kseb", "tsspdcl", "uppcl"}, []string{"electricity"}},
	{"Expenses:Utilities:Gas", []string{"mahanagargas", "indraprasthagas", "gujaratgas", "adanigas", "bharatgas", "indane", "hpgas"}, nil},
	{"Expenses:Health:Medical", []string{"pharmeasy", "apollo", "netmeds", "tata1mg", "medplus", "practo"},
		[]string{"pharmacy", "chemist", "chemists", "medical", "medicals", "hospital", "clinic", "diagnostics", "pathology"}},
	{"Expenses:Health:Fitness", []string{"cultfit", "curefit"}, []string{"gym", "fitness", "yoga"}},
	{"Expenses:Shopping:Clothes", []string{"myntra", "ajio", "zudio", "westside", "pantaloons", "uniqlo", "decathlon"}, nil},
	{"Expenses:Personal:Care", []string{"nykaa", "urbancompany", "lakme"}, []string{"salon", "parlour", "parlor", "barber", "spa"}},
}

var squashRe = regexp.MustCompile(`[^a-z0-9.]+`)
var wordRe = regexp.MustCompile(`[^a-z0-9]+`)

// GuessCategory names the starter category a known merchant's spend belongs to, "" when it isn't one.
func GuessCategory(counterparty, vpa string) string {
	text := strings.ToLower(counterparty + " " + vpa)
	squashed := squashRe.ReplaceAllString(text, "")
	words := " " + strings.Join(strings.Fields(wordRe.ReplaceAllString(text, " ")), " ") + " "
	for _, m := range knownMerchants {
		for _, b := range m.brands {
			if len(b) >= 5 && strings.Contains(squashed, b) || len(b) < 5 && strings.Contains(words, " "+b+" ") {
				return m.cat
			}
		}
		for _, w := range m.words {
			if strings.Contains(words, " "+w+" ") {
				return m.cat
			}
		}
	}
	return ""
}

// brandNoise are words in names and UPI IDs that say nothing about the merchant.
var brandNoise = map[string]bool{
	"pvt": true, "private": true, "ltd": true, "limited": true, "india": true, "indian": true, "store": true, "stores": true,
	"enterprises": true, "enterprise": true, "services": true, "service": true, "technologies": true, "solutions": true,
	"retail": true, "online": true, "payment": true, "payments": true, "merchant": true, "upi": true, "paytm": true,
	"icici": true, "hdfc": true, "hdfcbank": true, "axis": true, "axisbank": true, "okaxis": true, "okicici": true,
	"okhdfcbank": true, "oksbi": true, "ybl": true, "ibl": true, "axl": true, "sbi": true, "kotak": true, "yesbank": true,
	"pay": true, "name": true, "trading": true, "traders": true, "and": true, "the": true, "shop": true, "mart": true,
}

// brandWords are the distinctive words of a merchant name or UPI ID ("SWIGGY INSTAMART",
// "swiggy.stores@icici" → swiggy, instamart).
func brandWords(s string) []string {
	var out []string
	for _, w := range strings.Fields(wordRe.ReplaceAllString(strings.ToLower(s), " ")) {
		if len(w) >= 4 && !brandNoise[w] && strings.Trim(w, "0123456789") == w {
			out = append(out, w)
		}
	}
	return out
}

// learnedAccount is the category the household confirmed most for another merchant sharing a
// distinctive word with this one: confirming "SWIGGY" once teaches "swiggy.stores@icici" too.
// Overridden memories don't count.
func learnedAccount(ctx context.Context, q db.Q, household int64, counterparty, vpa string) (*int64, string, error) {
	words := brandWords(counterparty + " " + vpa)
	if len(words) == 0 {
		return nil, "", nil
	}
	pats := make([]string, len(words))
	for i, w := range words {
		pats[i] = "%" + w + "%"
	}
	var id int64
	var name string
	err := q.QueryRow(ctx, `SELECT m.account_id, a.name FROM merchant_memory m JOIN account a ON a.id = m.account_id
		WHERE m.household_id = $1 AND m.merchant_key ILIKE ANY ($2) AND m.confirmations > m.overrides AND a.closed_on IS NULL
		GROUP BY m.account_id, a.name ORDER BY sum(m.confirmations - m.overrides) DESC, m.account_id LIMIT 1`,
		household, pats).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return &id, name, nil
}

// guessAccount is the category to suggest for a merchant the household hasn't confirmed: what it
// confirmed for a similar merchant first, else the known-merchant list (nil when neither knows).
func guessAccount(ctx context.Context, q db.Q, household int64, counterparty, vpa string) (*int64, string, error) {
	if id, name, err := learnedAccount(ctx, q, household, counterparty, vpa); err != nil || id != nil {
		return id, name, err
	}
	cat := GuessCategory(counterparty, vpa)
	if cat == "" {
		return nil, "", nil
	}
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM account WHERE household_id = $1 AND name = $2 AND closed_on IS NULL`, household, cat).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return &id, cat, nil
}
