// Package categorize guesses a spend's category from the merchant's name, so a Swiggy order or an
// ice cream shop arrives already filed under the right category and the member is only asked for
// context (who it was for, a note). Merchant memory, once the household has confirmed a merchant,
// always wins over this guess.
package categorize

import (
	"regexp"
	"strings"
)

type rule struct {
	cat   string
	words []string
}

// rules are checked in order; the first rule with a matching word wins. Words match whole words
// (or the start of a UPI handle: "swiggy" matches "swiggyinstamart@icici").
var rules = []rule{
	{"Expenses:Food:Groceries", []string{"instamart", "blinkit", "zepto", "bigbasket", "bbnow", "dmart", "avenue supermarts",
		"jiomart", "more retail", "nature s basket", "naturesbasket", "grofers", "reliance fresh", "ratnadeep", "spar",
		"star bazaar", "kirana", "grocery", "groceries", "vegetables", "sabzi", "milk", "dairy", "country delight", "milkbasket"}},
	{"Expenses:Food:Delivery", []string{"swiggy", "zomato", "eatsure", "box8", "faasos", "rebel foods", "magicpin", "eatclub"}},
	{"Expenses:Food:Dining", []string{"ice cream", "icecream", "baskin", "naturals", "kwality", "havmor", "amul", "gelato",
		"cream stone", "creamstone", "starbucks", "cafe", "coffee", "chai", "tea", "third wave", "blue tokai", "ccd",
		"cafe coffee day", "dominos", "domino s", "pizza", "mcdonald", "mcdonalds", "kfc", "burger", "subway", "haldiram",
		"restaurant", "resto", "dhaba", "bistro", "bakery", "bakers", "sweets", "mithai", "biryani", "kitchen", "eatery",
		"food", "foods", "bar", "brewery", "pub", "canteen", "juice", "chaayos", "theobroma", "wow momo", "behrouz"}},
	{"Expenses:Transport:Cabs", []string{"uber", "ola", "olacabs", "ani technologies", "rapido", "blusmart", "meru",
		"namma yatri", "auto", "taxi", "cab"}},
	{"Expenses:Transport:Fuel", []string{"petrol", "fuel", "diesel", "hpcl", "bpcl", "iocl", "indian oil", "bharat petroleum",
		"hindustan petroleum", "shell", "nayara", "filling station", "petroleum"}},
	{"Expenses:Transport:Public", []string{"metro", "dmrc", "bmrcl", "mmrda", "best", "bus", "fastag", "toll", "parking"}},
	{"Expenses:Travel:Tickets", []string{"irctc", "indigo", "interglobe", "air india", "vistara", "akasa", "spicejet",
		"makemytrip", "goibibo", "cleartrip", "easemytrip", "ixigo", "redbus", "abhibus", "airline", "airlines", "airways"}},
	{"Expenses:Travel:Stay", []string{"oyo", "airbnb", "booking com", "agoda", "hotel", "hotels", "resort", "inn", "treebo", "fabhotels"}},
	{"Expenses:Entertainment:Subscriptions", []string{"netflix", "spotify", "hotstar", "disney", "prime video", "youtube",
		"google play", "apple com", "itunes", "jiocinema", "sonyliv", "zee5", "audible", "kindle unlimited", "chatgpt", "openai",
		"claude", "anthropic", "notion", "github"}},
	{"Expenses:Entertainment:Outings", []string{"bookmyshow", "pvr", "inox", "cinepolis", "cinema", "movies", "district", "paytm insider", "insider"}},
	{"Expenses:Utilities:Mobile-Internet", []string{"airtel", "jio", "reliance jio", "vodafone", "vi", "bsnl", "act fibernet",
		"hathway", "excitel", "tata play", "broadband", "recharge", "postpaid", "prepaid"}},
	{"Expenses:Utilities:Electricity", []string{"electricity", "bescom", "msedcl", "mahadiscom", "tata power", "adani electricity",
		"bses", "tneb", "tangedco", "cesc", "torrent power", "power"}},
	{"Expenses:Utilities:Gas", []string{"mahanagar gas", "igl", "indraprastha gas", "gujarat gas", "adani gas", "lpg", "indane",
		"hp gas", "bharatgas", "cylinder"}},
	{"Expenses:Utilities:Water", []string{"water", "jal board", "bwssb"}},
	{"Expenses:Health:Medical", []string{"apollo", "pharmacy", "pharma", "chemist", "medical", "medicals", "medplus", "1mg",
		"tata 1mg", "pharmeasy", "netmeds", "hospital", "clinic", "diagnostics", "lab", "labs", "dr", "doctor", "dental"}},
	{"Expenses:Health:Fitness", []string{"cult", "cultfit", "curefit", "gym", "fitness", "yoga", "decathlon"}},
	{"Expenses:Health:Insurance", []string{"insurance", "lic", "star health", "hdfc ergo", "icici lombard", "niva bupa", "acko", "policybazaar"}},
	{"Expenses:Shopping:Clothes", []string{"myntra", "ajio", "zara", "h m", "uniqlo", "westside", "pantaloons", "max fashion",
		"lifestyle", "shoppers stop", "fabindia", "nykaa fashion", "bata", "puma", "nike", "adidas"}},
	{"Expenses:Shopping:Electronics", []string{"croma", "reliance digital", "vijay sales", "apple", "samsung", "oneplus", "xiaomi", "mi store"}},
	{"Expenses:Shopping:Household", []string{"amazon", "flipkart", "meesho", "ikea", "pepperfry", "urban company", "urbanclap",
		"hardware", "home centre", "nykaa", "purplle"}},
	{"Expenses:Personal:Care", []string{"salon", "parlour", "parlor", "barber", "spa", "lakme", "naturals salon", "jawed habib"}},
	{"Expenses:Education:Fees", []string{"school", "college", "university", "tuition", "coaching", "academy", "byju", "unacademy", "coursera", "udemy"}},
	{"Expenses:Education:Books", []string{"books", "bookstore", "crossword", "stationery"}},
	{"Expenses:Donations", []string{"temple", "mandir", "trust", "donation", "gurudwara", "church", "masjid", "charity", "foundation"}},
	{"Expenses:Fees:Bank", []string{"annual fee", "late fee", "gst on", "service charge", "finance charge", "interest charged"}},
}

var nonWord = regexp.MustCompile(`[^a-z0-9]+`)

// norm lowercases and turns punctuation into spaces: "SWIGGY*ORDER" → "swiggy order".
func norm(s string) string {
	return " " + strings.TrimSpace(nonWord.ReplaceAllString(strings.ToLower(s), " ")) + " "
}

// Guess returns the category a merchant's name or UPI ID points to, or "" when nothing is clear.
// A UPI handle is matched on its part before the @ ("swiggy.stores@axb" → "swiggy stores").
func Guess(counterparty, vpa string) string {
	texts := []string{counterparty}
	if at := strings.IndexByte(vpa, '@'); at > 0 {
		texts = append(texts, vpa[:at])
	}
	for _, r := range rules {
		for _, t := range texts {
			n := norm(t)
			if strings.TrimSpace(n) == "" {
				continue
			}
			for _, w := range r.words {
				if strings.Contains(n, " "+w+" ") || (len(w) >= 5 && strings.Contains(n, " "+w)) {
					return r.cat
				}
			}
		}
	}
	return ""
}

// Label is a category for people: "Expenses:Food:Delivery" → "Food · Delivery".
func Label(name string) string {
	parts := strings.Split(name, ":")
	if len(parts) > 1 && (parts[0] == "Expenses" || parts[0] == "Income") {
		parts = parts[1:]
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(p, "-", " / ")
	}
	return strings.Join(parts, " · ")
}
