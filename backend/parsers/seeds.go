package parsers

import (
	"context"
	"encoding/json"
	"regexp"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Seed is a template written by hand for a wording the phone's bundled templates miss. Seeds are
// stored as active parser_template rows (origin human), so the server reads them and phones get them
// from GET /templates without a new app release. They read the redacted text.
type Seed struct {
	Sender  string // one sender header; SenderPattern generalises it
	DocKind string
	Spec    Spec
}

const (
	seedAmt  = `(?:rs\.?|inr|₹)\s*(?<amount>[0-9][0-9,]*(?:\.[0-9]{1,2})?)`
	seedTail = `(?:\s*\n[\s\S]*|\s+not\s+you[\s\S]*)?`
)

// Seeds are the hand-written templates (synthetic examples in seeds_test.go).
var Seeds = []Seed{
	// Txn Rs.116.82 / On HDFC Bank Card 4250 / At *bdpg@hdfcbank / by UPI 433512345678 / On 03-12
	// (a UPI payment from a RuPay credit card).
	{Sender: "VM-HDFCBK", DocKind: "card_txn", Spec: Spec{Direction: "debit", AccountKind: "card",
		Pattern: `(?i)txn\s+` + seedAmt + `\s+on\s+hdfc\s+bank\s+card\s+(?:[x*]+)?(?<last4>[0-9]{4})\s+at\s+(?<counterparty>[^\n]+?)` +
			`(?:\s+by\s+upi\s+(?<ref>[0-9]{6,}))?(?:\s+on\s+[0-9][^\s]*(?:\s+[0-9:]+)?)?` + seedTail}},
	// Spent Rs.1,299.00 From HDFC Bank Card x4417 At AMAZON On 2026-12-02:13:05:11 (the newer wording;
	// "On HDFC Bank Card" is bundled in the app).
	{Sender: "VM-HDFCBK", DocKind: "card_txn", Spec: Spec{Direction: "debit", AccountKind: "card",
		Pattern: `(?i)spent\s+` + seedAmt + `\s+from\s+hdfc\s+bank\s+card\s+(?:[x*]+)?(?<last4>[0-9]{4})\s+at\s+(?<counterparty>[^\n]+?)` +
			`\s+on\s+[0-9][^\s]*` + seedTail}},
	// PAYMENT ALERT! / INR 5000.00 deducted from HDFC Bank A/C No 9270 towards NJ INDIA INVEST PVT LTD UMRN: HDFCXX5088
	// (an e-mandate / NACH debit: SIPs, loan EMIs, insurance).
	{Sender: "VM-HDFCBK", DocKind: "bank_txn", Spec: Spec{Direction: "debit", AccountKind: "bank",
		Pattern: `(?i)(?:payment\s+alert!?\s*)?` + seedAmt + `\s+deducted\s+from\s+hdfc\s+bank\s+a/c\s+(?:no\.?\s*)?(?:[x*]+)?(?<last4>[0-9]{4})` +
			`\s+towards\s+(?<counterparty>[^\n]+?)\s+umrn\s*:?\s*\S+(?:\s[\s\S]*)?`}},
}

// EnsureSeeds stores the seed templates that aren't stored yet (idempotent).
func EnsureSeeds(ctx context.Context, q db.Q) error {
	for _, s := range Seeds {
		b, err := json.Marshal(s.Spec)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO parser_template (sender_pattern, doc_kind, spec, origin, status)
			VALUES ($1, $2, $3, 'human', 'active') ON CONFLICT (doc_kind, (spec->>'pattern')) DO NOTHING`,
			SenderPattern(s.Sender), s.DocKind, b); err != nil {
			return err
		}
	}
	return nil
}

// notices are messages about money that are not a transaction on the holder's account: the bank
// reports the money itself separately, so reading them would count it twice.
var notices = []*regexp.Regexp{
	// "Your 1 SIP transaction(s) of Rs. 5000 has been processed on 25.11.26" (a fund distributor:
	// the bank's mandate debit is the transaction).
	regexp.MustCompile(`(?i)\bsip\b[^\n]{0,80}\b(?:has|have)\s+been\s+(?:processed|registered|confirmed|accepted)`),
	// "we've successfully initiated your airline refund of Rs.3516.0 ... in your source account"
	// (the credit arrives later as its own alert).
	regexp.MustCompile(`(?i)\binitiated\s+(?:your\s+|a\s+)?(?:[a-z]+\s+)?refund\b|\brefund\b[^\n.]{0,80}\b(?:initiated|will\s+be\s+(?:credited|processed|reflected))`),
}

// Notice reports a message that is about money but not a transaction (see notices).
func Notice(text string) bool {
	for _, re := range notices {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}
