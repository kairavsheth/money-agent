package email

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/docread"
	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/sources"
)

// fakeDocs answers pdf_classify and pdf_extract from fixed answers, and counts calls.
type fakeDocs struct {
	kind     string
	readings map[string]string // group -> answer
	classify int
	extract  int
	texts    []string
}

func (f *fakeDocs) Classify(ctx context.Context, hh int64, subject string, in docread.Input) (string, error) {
	f.classify++
	return f.kind, nil
}

func (f *fakeDocs) Extract(ctx context.Context, hh int64, subject, group string, in docread.Input) (json.RawMessage, string, error) {
	f.extract++
	f.texts = append(f.texts, in.Text)
	ans, ok := f.readings[group]
	if !ok {
		return nil, "", fmt.Errorf("no reading for %s", group)
	}
	return json.RawMessage(ans), "claude-haiku-5-5", nil
}

func doc(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../../testdata/documents/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (w *world) payment(day string, paise int64, payee string, member int64) int64 {
	ctx := context.Background()
	var raw, id int64
	w.must(w.d.Sys.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'sms', $3, $4::date, 'HDFCBK', 'Txn', $3) RETURNING id`, w.hh, member,
		fmt.Sprintf("t-%s-%d-%s-%d", day, paise, payee, member), day).Scan(&raw))
	w.must(w.d.Sys.QueryRow(ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
		direction, confidence, counterparty) VALUES ($1, $2, $3, $4, $5, $6, 'debit', 0.9, $7) RETURNING id`,
		w.hh, member, raw, fmt.Sprintf("d-%d", raw), day, paise, payee).Scan(&id))
	return id
}

const invoiceReading = `{"seller": "BRICKWORKS TOYS PRIVATE LIMITED", "invoice_no": "BWT-XX0417", "order_ref": null,
  "date": "25-Nov-2026", "total": "798.00",
  "items": [{"description": "Star Cruiser Mini Build", "quantity": "1", "amount": "399.00"},
            {"description": "Space Rover Mini Build", "quantity": "1", "amount": "399.00"}],
  "paid": [{"method": "points", "amount": "271.00", "last4": null}, {"method": "card", "amount": "527.00", "last4": "4321"}],
  "summary": "Two Mini Build toy sets", "confidence": 0.95}`

// Kairav 2026-12-15: "an invoice from amazon should be read and context should be added to txn".
// The emailed invoice is named by its subject, read by the model, and matched to the card payment of
// the part paid by card (the points part never reaches a payment); the payment's page then says what
// was bought, from whom, and the invoice number.
func TestInvoiceAddsContextToPayment(t *testing.T) {
	w := setup(t, false)
	ctx := context.Background()
	other := w.payment("2026-11-25", 52700, "UPI-RAVI", w.dad) // same amount, Dad's, no name: never shared on amount alone
	pid := w.payment("2026-11-25", 52700, "BRICKWORKS TOYS", w.me)
	f := &fakeDocs{readings: map[string]string{docread.GroupPurchase: invoiceReading}}
	w.in.Docs = f
	res := w.receive("kairav@mail.example.in", buildMail("Brickworks <billing@brickworks.example>", "Store Purchase Invoice Copy",
		textPart("Please find the attached Tax Invoice for your purchase."), filePart("SL10397.pdf", "application/pdf", doc(t, "invoice.pdf"))))
	if a := res.Attachments[0]; a.Status != "read" {
		t.Fatalf("invoice: %+v", a)
	}
	if f.classify != 0 || f.extract != 1 {
		t.Fatalf("named by rules, read once: classify=%d extract=%d", f.classify, f.extract)
	}
	if n := w.count(`SELECT count(*) FROM pdf_document WHERE kind = 'invoice' AND status = 'matched' AND proposal_id = $1 AND total_paise = 79800`, pid); n != 1 {
		t.Fatal("the invoice should be matched to the card payment")
	}
	if n := w.count(`SELECT count(*) FROM proposal_evidence WHERE proposal_id = $1 AND kind = 'invoice'`, pid); n != 1 {
		t.Fatal("the invoice is evidence on the payment")
	}
	if n := w.count(`SELECT count(*) FROM proposal_evidence WHERE proposal_id = $1`, other); n != 0 {
		t.Fatal("Dad's payment of the same amount must not take it")
	}
	var d *sources.Detail
	w.must(db.InTx(ctx, w.d.Sys, func(tx pgx.Tx) (err error) {
		d, err = sources.ForProposal(ctx, tx, w.hh, pid)
		return
	}))
	facts := map[string]string{}
	for _, f := range d.Facts {
		facts[f.Label] = f.Value
	}
	if facts["Bought"] != "Two Mini Build toy sets" || facts["Invoice"] != "BWT-XX0417" || facts["Seller"] == "" ||
		facts["Items"] != "Star Cruiser Mini Build, Space Rover Mini Build" {
		t.Fatalf("payment facts: %+v", d.Facts)
	}
	var invoiceSource bool
	for _, s := range d.Sources {
		if s.Kind == sources.Email && s.Role == sources.Enriched {
			invoiceSource = true
		}
	}
	if !invoiceSource {
		t.Fatalf("the invoice email should be in the source trail: %+v", d.Sources)
	}
	// The same mail again changes nothing; the model isn't asked twice.
	w.receive("kairav@mail.example.in", buildMail("Brickworks <billing@brickworks.example>", "Store Purchase Invoice Copy",
		textPart("Please find the attached Tax Invoice for your purchase."), filePart("SL10397.pdf", "application/pdf", doc(t, "invoice.pdf"))))
	if f.extract != 1 {
		t.Fatalf("read again: %d", f.extract)
	}
}

// An invoice whose payment isn't in yet stays unmatched; the follow-up after /tick's pending files
// links it once the payment arrives.
func TestInvoiceMatchedWhenPaymentArrives(t *testing.T) {
	w := setup(t, false)
	w.in.Docs = &fakeDocs{readings: map[string]string{docread.GroupPurchase: invoiceReading}}
	w.receive("kairav@mail.example.in", buildMail("Brickworks <billing@brickworks.example>", "Your invoice",
		textPart("attached"), filePart("SL10397.pdf", "application/pdf", doc(t, "invoice.pdf"))))
	if n := w.count(`SELECT count(*) FROM pdf_document WHERE status = 'unmatched'`); n != 1 {
		t.Fatal("unmatched until the payment comes")
	}
	pid := w.payment("2026-11-26", 52700, "PAYU*BRICKWORKS", w.me)
	if _, err := w.in.DocFollowUp(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM pdf_document WHERE status = 'matched' AND proposal_id = $1`, pid); n != 1 {
		t.Fatal("matched by the follow-up")
	}
}

// A file the rules can't name is named by the cheap model on its redacted first page; a kind that
// feeds nothing is kept without a reading.
func TestUnnamedDocumentClassifiedByModel(t *testing.T) {
	w := setup(t, false)
	f := &fakeDocs{kind: docread.Corporate, readings: map[string]string{docread.GroupPurchase: `{"seller": "Synthetic Life Insurance Corporation",
		"invoice_no": "R-55120", "order_ref": null, "date": "02-Dec-2026", "total": "12,450.00", "items": [], "paid": [],
		"summary": "Renewal premium", "confidence": 0.9}`}}
	w.in.Docs = f
	res := w.receive("kairav@mail.example.in", buildMail("Company Secretary <cs@synthco.example>", "Message to shareholders",
		textPart("attached"), filePart("letter.pdf", "application/pdf", doc(t, "receipt.pdf"))))
	// receipt.pdf's first page says "PAYMENT RECEIPT": the text rules name it, no model needed.
	if f.classify != 0 {
		t.Fatalf("text rules should name a receipt: %d", f.classify)
	}
	if a := res.Attachments[0]; a.Status != "read" {
		t.Fatalf("receipt: %+v", a)
	}
	res = w.receive("kairav@mail.example.in", buildMail("Company Secretary <cs@synthco.example>", "Message to shareholders 2",
		textPart("attached"), filePart("letter.pdf", "application/pdf", doc(t, "letter.pdf"))))
	if f.classify != 1 || f.extract != 1 {
		t.Fatalf("model names it: classify=%d extract=%d", f.classify, f.extract)
	}
	if n := w.count(`SELECT count(*) FROM pdf_document WHERE kind = 'corporate' AND classified_by = 'model' AND status = 'kept'`); n != 1 {
		t.Fatal("kept as corporate")
	}
}

// A registrar's dividend intimation is read in code (no model) into the dividend tracker, with the
// gross, TDS and net the intimation prints.
func TestDividendPDFReadInCode(t *testing.T) {
	w := setup(t, false)
	f := &fakeDocs{}
	w.in.Docs = f
	res := w.receive("kairav@mail.example.in", buildMail("Registrar <noreply@in.mpms.mufg.com>",
		"Synthetic Paints Limited - Dividend Credit Intimation - XXXXXXXX6802", textPart("Please find attached."),
		filePart("884525.pdf", "application/pdf", doc(t, "dividend.pdf"))))
	if a := res.Attachments[0]; a.Status != "read" {
		t.Fatalf("dividend: %+v", a)
	}
	if f.classify+f.extract != 0 {
		t.Fatal("no model for dividends")
	}
	if n := w.count(`SELECT count(*) FROM dividend WHERE net_paise = 123300 AND gross_paise = 137000 AND tds_paise = 13700`); n != 1 {
		t.Fatal("the dividend tracker should hold gross, TDS and net")
	}
	if n := w.count(`SELECT count(*) FROM pdf_document WHERE kind = 'dividend' AND read_by = 'code' AND status = 'read'`); n != 1 {
		t.Fatal("document kept")
	}
}

// fundsAccount registers a broker funds account for member with client code code.
func (w *world) fundsAccount(member int64, broker, code string) int64 {
	ctx := context.Background()
	var reg int64
	w.must(db.InTx(ctx, w.d.Sys, func(tx pgx.Tx) error {
		acc, err := ledger.EnsureAccount(ctx, tx, w.hh, "Assets:Broker:Synthetic:"+code+":Funds", "asset", &member)
		if err != nil {
			return err
		}
		if reg, err = db.NextID(ctx, tx, "account_registry"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO account_registry (id, household_id, account_id, kind, institution, legal_owner_member_id, purpose)
			VALUES ($1, $2, $3, 'wallet', 'SYNTHETIC BROKING LIMITED', $4, 'investment')`, reg, w.hh, acc, member); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO account_access (registry_id, member_id, role) VALUES ($1, $2, 'manager')`, reg, member); err != nil {
			return err
		}
		dacc, err := ledger.EnsureAccount(ctx, tx, w.hh, "Assets:Investments:Demat:"+code, "asset", &member)
		if err != nil {
			return err
		}
		demat, err := db.NextID(ctx, tx, "account_registry")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO account_registry (id, household_id, account_id, kind, institution, legal_owner_member_id, purpose)
			VALUES ($1, $2, $3, 'demat', 'SYNTHETIC BROKING LIMITED', $4, 'investment')`, demat, w.hh, dacc, member); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO broker_funds (registry_id, household_id, owner_member_id, demat_registry_id, broker, client_code)
			VALUES ($1, $2, $3, $4, $5, $6)`, reg, w.hh, member, demat, broker, code)
		return err
	}))
	return reg
}

// A broker's weekly statement of account whose closing balance the code can't find is read by the
// model with its balances left in, and checks the broker funds account like any funds statement.
func TestBrokerLedgerChecksFundsAccount(t *testing.T) {
	w := setup(t, false)
	reg := w.fundsAccount(w.me, "synthetic", "7700123")
	f := &fakeDocs{readings: map[string]string{docread.GroupFunds: `{"broker": "SYNTHETIC BROKING LIMITED", "client_code": "7700123",
		"as_of": "07/11/2026", "closing": "3,749.60", "side": "credit", "confidence": 0.9}`}}
	w.in.Docs = f
	res := w.receive("kairav@mail.example.in", buildMail("NJ <reports@info.njindiaonline.in>",
		"Capital Market SOA for UCC 7700123 from 01/11/2026 To 07/11/2026", textPart("attached"),
		filePart("LDWK_7700123_Grp1_07112026.PDF", "application/pdf", doc(t, "ledger.pdf"))))
	if a := res.Attachments[0]; a.Status != "imported" {
		t.Fatalf("ledger: %+v", a)
	}
	if len(f.texts) != 1 || !contains(f.texts[0], "3,749.60") {
		t.Fatalf("a statement's reader sees its balances: %q", f.texts)
	}
	if n := w.count(`SELECT count(*) FROM funds_statement WHERE funds_registry_id = $1 AND closing_paise = 374960 AND as_of = '2026-11-07'`, reg); n != 1 {
		t.Fatal("the funds statement should be recorded")
	}
	if n := w.count(`SELECT count(*) FROM pdf_document WHERE kind = 'broker_ledger' AND status = 'checked' AND read_by = 'claude-haiku-5-5'`); n != 1 {
		t.Fatal("document checked")
	}
	// The books hold nothing for the account yet: the difference is a funds_mismatch card.
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'funds_mismatch'`); n != 1 {
		t.Fatal("mismatch card")
	}
}

// Exchange trade confirmations wait for the contract notes; days later, trades no contract note
// booked go on one card for the member.
func TestTradesWithoutContractNote(t *testing.T) {
	w := setup(t, false)
	w.in.Docs = &fakeDocs{readings: map[string]string{docread.GroupTrades: `{"broker": "SYNTHETIC BROKING LIMITED", "client_code": "7700123",
		"trades": [{"date": "12-Nov-2026", "security": "SYNTHCO", "isin": null, "side": "buy", "quantity": "10", "price": "1,520.50"},
		           {"date": "12-Nov-2026", "security": "TESTINFRA", "isin": null, "side": "sell", "quantity": "5", "price": "210.00"}],
		"confidence": 0.9}`}}
	res := w.receive("kairav@mail.example.in", buildMail("NSE <nse_alerts@nse.co.in>", "Trades executed at NSE", textPart("attached"),
		filePart("trade_details_ABCXXXXX4F_6313715662.pdf", "application/pdf", doc(t, "trades.pdf"))))
	if a := res.Attachments[0]; a.Status != "read" {
		t.Fatalf("trades: %+v", a)
	}
	if _, err := w.in.DocFollowUp(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'trades_unconfirmed' AND member_id = $1`, w.me); n != 1 {
		t.Fatal("one card for the member")
	}
	if n := w.count(`SELECT count(*) FROM pdf_document WHERE kind = 'trades' AND status = 'checked' AND note LIKE '12 Nov 2026:%'`); n != 1 {
		t.Fatal("document checked, with what isn't booked")
	}
}

// While a backfill run's processing is external, an old document waits for the backfill processor;
// its answer is checked like a model's and filed on the next tick.
func TestDocumentReadByBackfillProcessor(t *testing.T) {
	w := setup(t, false)
	f := &fakeDocs{}
	w.in.Docs = f
	ctx := context.Background()
	if _, err := w.d.Sys.Exec(ctx, `INSERT INTO backfill_run (household_id, since, requested_by, processing)
		VALUES ($1, '2025-01-01', $2, 'external')`, w.hh, w.me); err != nil {
		t.Fatal(err)
	}
	pid := w.payment("2026-11-25", 52700, "BRICKWORKS TOYS", w.me)
	res := w.receive("kairav@mail.example.in", buildMail("Brickworks <billing@brickworks.example>", "Store Purchase Invoice Copy",
		textPart("attached"), filePart("SL10397.pdf", "application/pdf", doc(t, "invoice.pdf"))))
	if a := res.Attachments[0]; a.Status != "pending" || f.extract != 0 {
		t.Fatalf("waits for the processor: %+v extract=%d", a, f.extract)
	}
	items, err := external.Pending(ctx, w.d.Sys, w.hh, external.KindDoc, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("queued: %v %+v", err, items)
	}
	var item DocItem
	w.must(json.Unmarshal(items[0].Input, &item))
	if item.Kind != docread.Invoice || !contains(item.Text, "INVOICE TOTAL") || !contains(item.Text, "XX4321") {
		t.Fatalf("item: %+v", item)
	}
	// An amount the text doesn't print is refused.
	bad := `{"kind": "invoice", "reading": {"seller": "BRICKWORKS", "invoice_no": null, "order_ref": null, "date": null, "total": "999.00",
		"items": [], "paid": [], "summary": null, "confidence": 0.9}}`
	if _, err := ApplyDoc(ctx, w.d.Sys, nil, items[0], json.RawMessage(bad), w.in.now()); err == nil {
		t.Fatal("an invented total must be refused")
	}
	good := `{"kind": "invoice", "reading": ` + invoiceReading + `}`
	if st, err := ApplyDoc(ctx, w.d.Sys, nil, items[0], json.RawMessage(good), w.in.now()); err != nil || st != "answered" {
		t.Fatalf("apply: %s %v", st, err)
	}
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM pdf_document WHERE status = 'matched' AND proposal_id = $1 AND read_by = 'processor'`, pid); n != 1 {
		t.Fatal("filed from the processor's answer")
	}
	if f.extract+f.classify != 0 {
		t.Fatal("no model calls")
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
