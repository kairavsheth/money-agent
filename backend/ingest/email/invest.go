package email

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/ais"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/docread"
	householdpkg "github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invest/brokermail"
	"github.com/kairavsheth/money-agent/backend/invest/cas"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/invest/dcas"
	"github.com/kairavsheth/money-agent/backend/secrets"
)

// Investment documents arrive by email too: brokers send each day's contract note, the depositories
// (NSDL, CDSL) a monthly consolidated account statement of every demat account, and the fund
// registrars (CAMS, KFintech) a mutual-fund CAS. They are told apart from bank statements by the
// email's subject and file name, and by who sent them, then imported through the same paths as an
// upload. Failures become the same inbox items as a statement's: never a manual download step.

var (
	contractNoteWords = regexp.MustCompile(`(?i)contract[\s_-]*note`)
	casWords          = regexp.MustCompile(`(?i)\bcas\b|\becas\b|consolidated[\s_-]+account[\s_-]+statement`)
	// casSenders are the depositories' and registrars' mail domains.
	aisWords   = regexp.MustCompile(`(?i)annual[\s_-]*information[\s_-]*statement|\bais\b|(?:^|[\s_-])AIS[\s_.-]`)
	aisSenders = []string{"incometax.gov.in", "insight.gov.in"}
	casSenders = []string{"nsdl.co.in", "nsdl.com", "cdslindia.com", "cdslstatement.com", "camsonline.com", "kfintech.com",
		"karvy.com", "mfcentral.com"}
)

// investKind says which investment document an attachment is: "contract_note", "cas", "funds" (a
// broker's funds or ledger statement) or "".
func investKind(a attachment, data []byte) string {
	words := a.fileName + " " + a.subject
	if aisWords.MatchString(words) {
		return "ais"
	}
	for _, d := range aisSenders {
		if from := strings.ToLower(a.headerFrom); (strings.HasSuffix(from, "@"+d) || strings.HasSuffix(from, "."+d)) && statement.IsPDF(data) {
			return "ais"
		}
	}
	if contractNoteWords.MatchString(words) || bytes.Contains(data[:min(len(data), 512)], []byte("<contract_note")) {
		return "contract_note"
	}
	if brokermail.IsFundsStatement(a.fileName, a.subject) && !casWords.MatchString(a.fileName) {
		return "funds"
	}
	if casWords.MatchString(words) {
		return "cas"
	}
	from := strings.ToLower(a.headerFrom)
	for _, d := range casSenders {
		if strings.HasSuffix(from, "@"+d) || strings.HasSuffix(from, "."+d) {
			return "cas"
		}
	}
	return ""
}

// addDemat registers a demat account found on a depository statement for the member whose PAN it
// carries: the participant's name as the institution, the client id's last four digits. A clash
// with an account already on file (same name and digits) leaves it to the member: nil, no error.
func (in *Intake) addDemat(ctx context.Context, household, owner int64, acc dcas.Account) (*dematAccount, error) {
	inst := strings.TrimSpace(acc.DPName)
	if inst == "" {
		inst = acc.Depository + " demat"
	}
	last4 := acc.Last4()
	var created householdpkg.Account
	err := db.AsMember(ctx, in.App, household, owner, func(tx pgx.Tx) (err error) {
		created, err = householdpkg.CreateAccount(ctx, tx, household, owner, householdpkg.Account{Kind: "demat", Institution: inst,
			Last4: &last4, LegalOwnerMemberID: owner, Purpose: "investment",
			Access: []householdpkg.Access{{MemberID: owner, Role: "manager"}}})
		return
	})
	if errors.Is(err, householdpkg.ErrConflict) || errors.Is(err, householdpkg.ErrInvalid) || errors.Is(err, householdpkg.ErrForbidden) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &dematAccount{candidate: candidate{RegistryID: created.ID, Kind: "demat", Institution: inst, Last4: last4}, owner: owner}, nil
}

// dematAccount is a demat account of the registry the recipient member can see.
type dematAccount struct {
	candidate
	owner int64
}

func (in *Intake) dematAccounts(ctx context.Context, a attachment) ([]dematAccount, error) {
	var out []dematAccount
	err := db.AsMember(ctx, in.App, a.household, a.member, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, kind, institution, COALESCE(last4, ''), legal_owner_member_id FROM account_registry
			WHERE kind = 'demat' ORDER BY id`)
		if err != nil {
			return err
		}
		var d dematAccount
		_, err = pgx.ForEachRow(rows, []any{&d.RegistryID, &d.Kind, &d.Institution, &d.Last4, &d.owner}, func() error {
			out = append(out, d)
			return nil
		})
		return err
	})
	return out, err
}

// panOwners maps each stored PAN in the household to its member.
func (in *Intake) panOwners(ctx context.Context, household int64) (map[string]int64, error) {
	out := map[string]int64{}
	if in.SecretsKey == nil {
		return out, nil
	}
	rows, err := in.Sys.Query(ctx, `SELECT member_id, sealed FROM member_secret WHERE household_id = $1`, household)
	if err != nil {
		return nil, err
	}
	type row struct {
		id     int64
		sealed []byte
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.sealed)
	})
	if err != nil {
		return nil, err
	}
	for _, r := range got {
		id, err := secrets.Open(in.SecretsKey, r.id, r.sealed)
		if err != nil {
			return nil, err
		}
		if id.PAN != "" {
			out[strings.ToUpper(id.PAN)] = r.id
		}
	}
	return out, nil
}

// panMatches compares a PAN as printed, possibly masked ("AB******9X"), with a full one.
func panMatches(printed, full string) bool {
	printed, full = strings.ToUpper(strings.TrimSpace(printed)), strings.ToUpper(full)
	if len(printed) != len(full) || printed == "" {
		return false
	}
	for i := range printed {
		if printed[i] != '*' && printed[i] != 'X' && printed[i] != full[i] {
			return false
		}
	}
	return true
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// matchNoteAccount finds the demat account a contract-note file is for: by the client code's last
// four digits, else by the investor's PAN (the owner's only demat account, or the one with the
// note's broker).
func (in *Intake) matchNoteAccount(ctx context.Context, a attachment, f *contractnote.File) (*int64, string, []candidate, error) {
	accts, err := in.dematAccounts(ctx, a)
	if err != nil {
		return nil, "", nil, err
	}
	all := make([]candidate, len(accts))
	for i, d := range accts {
		all[i] = d.candidate
	}
	if len(accts) == 0 {
		return nil, "there is no demat account in the registry for this contract note", nil, nil
	}
	pick := func(pool []dematAccount) []dematAccount {
		if len(pool) <= 1 || f.Broker == "" {
			return pool
		}
		var same []dematAccount
		for _, d := range pool {
			if contractnote.BrokerSlug(d.Institution) == f.Broker {
				same = append(same, d)
			}
		}
		if len(same) > 0 {
			return same
		}
		return pool
	}
	var code, pan string
	for _, n := range f.Notes {
		if code == "" {
			code = digitsOnly(n.ClientCode)
		}
		if pan == "" {
			pan = n.PAN
		}
	}
	var pool []dematAccount
	if code != "" {
		for _, d := range accts {
			if d.Last4 != "" && strings.HasSuffix(code, d.Last4) {
				pool = append(pool, d)
			}
		}
		pool = pick(pool)
	}
	if len(pool) != 1 && pan != "" {
		owners, err := in.panOwners(ctx, a.household)
		if err != nil {
			return nil, "", nil, err
		}
		var byPAN []dematAccount
		for full, m := range owners {
			if !panMatches(pan, full) {
				continue
			}
			for _, d := range accts {
				if d.owner == m {
					byPAN = append(byPAN, d)
				}
			}
		}
		if p := pick(byPAN); len(p) == 1 {
			pool = p
		}
	}
	if len(pool) == 1 {
		return &pool[0].RegistryID, "", nil, nil
	}
	reason := "the contract note's client code and PAN don't point to one demat account"
	return nil, reason, all, nil
}

// processInvest imports an investment document; like process, it returns an error only for
// failures worth retrying.
func (in *Intake) processInvest(ctx context.Context, a attachment, data []byte, passwords []string, hint, kind string, opt Options) error {
	useDocling := in.Docling != nil && (opt.Final || opt.RegistryID != nil || opt.Password != "")
	if kind == "contract_note" {
		var f *contractnote.File
		var err error
		if statement.IsPDF(data) {
			if in.Docling != nil && !useDocling {
				return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for docling", "document": kind}, nil, nil)
			}
			var d *statement.Docling
			if useDocling {
				var waiting bool
				if d, waiting, err = in.converter(ctx, a, data, passwords); err != nil {
					return err
				}
				if waiting {
					return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for the backfill processor",
						"document": kind}, nil, nil)
				}
			}
			f, err = contractnote.ParsePDF(ctx, data, passwords, in.Tools, d)
		} else {
			name := a.fileName
			if path.Ext(name) == "" && bytes.Contains(data[:min(len(data), 512)], []byte("<contract_note")) {
				name += ".xml"
			}
			f, err = contractnote.ParseFile(name, data)
		}
		switch {
		case errors.Is(err, statement.ErrLocked):
			return in.fail(ctx, a, "locked", in.lockedReason(), hint)
		case errors.Is(err, statement.ErrDoclingBusy) && a.attempts+1 < maxDoclingTries:
			return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for docling", "document": kind,
				"docling_busy": err.Error()}, nil, nil)
		case err != nil:
			return in.fail(ctx, a, "unreadable", "couldn't read the contract note: "+err.Error(), "")
		}
		return in.importNotes(ctx, a, data, f, opt)
	}

	if kind == "funds" {
		return in.importFunds(ctx, a, data, passwords, hint)
	}

	if kind == "ais" {
		return in.importAIS(ctx, a, data, passwords, hint)
	}

	// A registrar's other mail (a purchase confirmation, a newsletter) comes from the same senders:
	// unless the email says it is a CAS, a file that doesn't read as one is quietly ignored.
	unreadable := func(reason string) error {
		if !casWords.MatchString(a.fileName + " " + a.subject) {
			return in.setStatus(ctx, a, "ignored", map[string]any{"reason": reason}, nil, nil)
		}
		return in.fail(ctx, a, "unreadable", reason, "")
	}
	text := data
	if statement.IsPDF(data) {
		var err error
		if text, _, err = in.Tools.PDFText(ctx, data, passwords); errors.Is(err, statement.ErrLocked) {
			return in.fail(ctx, a, "locked", in.lockedReason(), hint)
		} else if err != nil {
			return unreadable("couldn't read the CAS: " + err.Error())
		}
	}
	dst, err := dcas.Parse(text)
	if err == nil {
		return in.importDepository(ctx, a, data, dst, opt)
	}
	if !errors.Is(err, dcas.ErrNotDepositoryCAS) {
		return unreadable("couldn't read the depository statement: " + err.Error())
	}
	mst, err := cas.Parse(text)
	if err != nil {
		return unreadable("couldn't read the CAS: " + err.Error())
	}
	mst.Warnings = append(mst.Warnings, cas.Check(mst)...)
	return in.importFundCAS(ctx, a, data, mst)
}

func (in *Intake) lockedReason() string {
	if in.SecretsKey == nil {
		return "the PDF is password-protected and no member details are configured (SECRETS_KEY)"
	}
	return "none of the passwords built from the email's hint and the household's details opened it"
}

// manageable checks the recipient may import into an account they chose.
func (in *Intake) manageable(ctx context.Context, a attachment, reg int64) (bool, error) {
	var ok bool
	err := db.AsMember(ctx, in.App, a.household, a.member, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT can_manage_registry($1)`, reg).Scan(&ok)
	})
	return ok, err
}

func (in *Intake) ownerPAN(ctx context.Context, household, owner int64) (string, error) {
	owners, err := in.panOwners(ctx, household)
	if err != nil {
		return "", err
	}
	for pan, m := range owners {
		if m == owner {
			return pan, nil
		}
	}
	return "", nil
}

func (in *Intake) importNotes(ctx context.Context, a attachment, data []byte, f *contractnote.File, opt Options) error {
	regID := opt.RegistryID
	if regID != nil {
		if ok, err := in.manageable(ctx, a, *regID); err != nil {
			return err
		} else if !ok {
			return in.fail(ctx, a, "unmatched", "the chosen account isn't one this member manages", "")
		}
	} else {
		var reason string
		var cands []candidate
		var err error
		if regID, reason, cands, err = in.matchNoteAccount(ctx, a, f); err != nil {
			return err
		}
		if regID == nil {
			return in.fail(ctx, a, "unmatched", reason, "", cands...)
		}
	}
	var owner int64
	if err := in.Sys.QueryRow(ctx, `SELECT legal_owner_member_id FROM account_registry WHERE id = $1`, *regID).Scan(&owner); err != nil {
		return err
	}
	pan, err := in.ownerPAN(ctx, a.household, owner)
	if err != nil {
		return err
	}
	var res *invest.ContractNoteResult
	err = db.InTx(ctx, in.Sys, func(tx pgx.Tx) (err error) {
		res, err = invest.ImportContractNotes(ctx, tx, invest.ContractNoteRequest{HouseholdID: a.household, ImporterID: a.member,
			RegistryID: *regID, OwnerPAN: pan, FileName: a.fileName, Data: data, File: f, IsPDF: statement.IsPDF(data)})
		return
	})
	switch {
	case errors.Is(err, invest.ErrNotVisible):
		return in.fail(ctx, a, "unmatched", "the account isn't in the registry", "")
	case errors.Is(err, invest.ErrBadDocument):
		return in.fail(ctx, a, "unreadable", err.Error(), "")
	case err != nil:
		return err
	}
	detail := map[string]any{"document": "contract_note", "notes": res.Notes, "notes_new": res.NotesNew, "trades_new": res.TradesNew}
	if res.AlreadyDone {
		detail["already_imported"] = true
	}
	if res.BilledNew > 0 {
		detail["dp_charges_booked"] = res.BilledNew
	}
	if len(res.Warnings) > 0 {
		detail["warnings"] = res.Warnings
	}
	return in.imported(ctx, a, detail, regID)
}

// importDepository records each demat account's holdings from an NSDL / CDSL statement, matching
// accounts by the client id's last four digits, else by the participant's name among the
// statement holder's demat accounts.
func (in *Intake) importDepository(ctx context.Context, a attachment, data []byte, st *dcas.Statement, opt Options) error {
	accts, err := in.dematAccounts(ctx, a)
	if err != nil {
		return err
	}
	var holder int64 = -1
	if st.PAN != "" {
		owners, err := in.panOwners(ctx, a.household)
		if err != nil {
			return err
		}
		if m, ok := owners[st.PAN]; ok {
			holder = m
		}
	}
	type pair struct {
		acc dcas.Account
		reg int64
	}
	var pairs []pair
	var warnings []string
	for _, acc := range st.Accounts {
		var pool []dematAccount
		if opt.RegistryID != nil && len(st.Accounts) == 1 {
			pool = []dematAccount{{candidate: candidate{RegistryID: *opt.RegistryID}}}
		}
		for _, d := range accts {
			if len(pool) == 0 && d.Last4 != "" && d.Last4 == acc.Last4() {
				pool = append(pool, d)
			}
		}
		// The registry's last four digits may be the broker's client code rather than the
		// depository's client id: then the participant's name decides, among the holder's accounts
		// (every visible one when the statement's PAN isn't on file).
		if len(pool) == 0 && acc.DPName != "" {
			dp := strings.ToLower(acc.DPName)
			for _, d := range accts {
				slug := contractnote.BrokerSlug(d.Institution)
				if (holder < 0 || d.owner == holder) && slug != "" && strings.Contains(dp, slug) {
					pool = append(pool, d)
				}
			}
		}
		// A demat account the registry has never heard of, on a statement whose PAN is a member's:
		// register it for that member, so nobody has to type in what the statement already says.
		if len(pool) == 0 && holder >= 0 && len(acc.Holdings) > 0 && opt.RegistryID == nil {
			d, err := in.addDemat(ctx, a.household, holder, acc)
			if err != nil {
				return err
			}
			if d != nil {
				accts = append(accts, *d)
				pool = append(pool, *d)
			}
		}
		if len(pool) != 1 {
			if len(acc.Holdings) > 0 {
				warnings = append(warnings, fmt.Sprintf("%s account %s (%s): no single demat account in the registry matches",
					acc.Depository, acc.BOID, acc.DPName))
			}
			continue
		}
		pairs = append(pairs, pair{acc, pool[0].RegistryID})
	}
	if opt.RegistryID != nil {
		if ok, err := in.manageable(ctx, a, *opt.RegistryID); err != nil {
			return err
		} else if !ok {
			return in.fail(ctx, a, "unmatched", "the chosen account isn't one this member manages", "")
		}
	}
	if len(pairs) == 0 {
		cands := make([]candidate, len(accts))
		for i, d := range accts {
			cands[i] = d.candidate
		}
		return in.fail(ctx, a, "unmatched", "no demat account in the registry matches the statement's accounts", "", cands...)
	}
	mismatches, recorded := 0, 0
	err = db.InTx(ctx, in.Sys, func(tx pgx.Tx) error {
		for _, p := range pairs {
			hs := make([]invest.DematHolding, len(p.acc.Holdings))
			for i, h := range p.acc.Holdings {
				hs[i] = invest.DematHolding{ISIN: h.ISIN, Name: h.Name, Qty: h.Qty}
			}
			res, err := invest.ImportDematHoldings(ctx, tx, invest.DematHoldingsRequest{HouseholdID: a.household, ImporterID: a.member,
				RegistryID: p.reg, FileName: a.fileName, Data: data, AsOf: st.AsOf, DPName: p.acc.DPName, Holdings: hs})
			if err != nil {
				return err
			}
			mismatches += res.Mismatches
			if !res.AlreadyDone {
				recorded++
			}
		}
		return nil
	})
	switch {
	case errors.Is(err, invest.ErrBadDocument), errors.Is(err, invest.ErrNotVisible):
		return in.fail(ctx, a, "unreadable", err.Error(), "")
	case err != nil:
		return err
	}
	detail := map[string]any{"document": "depository_cas", "as_of": st.AsOf.Format("2006-01-02"), "accounts": len(pairs),
		"holdings_mismatches": mismatches}
	if recorded == 0 {
		detail["already_imported"] = true
	}
	if w := append(warnings, st.Warnings...); len(w) > 0 {
		detail["warnings"] = w
	}
	reg := pairs[0].reg
	return in.imported(ctx, a, detail, &reg)
}

// importFundCAS imports a registrar's mutual-fund CAS for the member whose PAN it carries (else the
// recipient).
func (in *Intake) importFundCAS(ctx context.Context, a attachment, data []byte, st *cas.Statement) error {
	owner := a.member
	pan := ""
	if st.PAN != "" {
		owners, err := in.panOwners(ctx, a.household)
		if err != nil {
			return err
		}
		if m, ok := owners[strings.ToUpper(st.PAN)]; ok {
			owner, pan = m, strings.ToUpper(st.PAN)
		}
	}
	var res *invest.CASResult
	err := db.InTx(ctx, in.Sys, func(tx pgx.Tx) (err error) {
		res, err = invest.ImportCAS(ctx, tx, invest.CASRequest{HouseholdID: a.household, ImporterID: a.member, OwnerID: owner,
			OwnerPAN: pan, FileName: a.fileName, Data: data, Statement: st})
		return
	})
	switch {
	case errors.Is(err, invest.ErrBadDocument):
		return in.fail(ctx, a, "unreadable", err.Error(), "")
	case err != nil:
		return err
	}
	detail := map[string]any{"document": "fund_cas", "import_id": res.ImportID, "rows_new": res.RowsNew}
	if res.AlreadyDone {
		detail["already_imported"] = true
	}
	if len(res.Warnings) > 0 {
		detail["warnings"] = res.Warnings
	}
	return in.imported(ctx, a, detail, nil)
}

// imported marks an attachment done and settles anything the member was asked about it.
func (in *Intake) imported(ctx context.Context, a attachment, detail map[string]any, reg *int64) error {
	if err := in.setStatus(ctx, a, "imported", detail, reg, nil); err != nil {
		return err
	}
	_, err := in.Sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND status = 'open' AND dedupe_key LIKE $2`, a.household, fmt.Sprintf("email_att:%d:%%", a.id))
	return err
}

// importFunds records a broker's funds statement against the funds account it is for: the one with
// the client code it prints, else the recipient's only funds account with the broker that sent it.
func (in *Intake) importFunds(ctx context.Context, a attachment, data []byte, passwords []string, hint string) error {
	text := data
	switch ext := strings.ToLower(path.Ext(a.fileName)); {
	case statement.IsPDF(data):
		var err error
		if text, _, err = in.Tools.PDFText(ctx, data, passwords); errors.Is(err, statement.ErrLocked) {
			return in.fail(ctx, a, "locked", in.lockedReason(), hint)
		} else if err != nil {
			return in.fail(ctx, a, "unreadable", "couldn't read the funds statement: "+err.Error(), "")
		}
	case ext == ".xlsx" || ext == ".xls":
		sheets, err := contractnote.ReadSheets(a.fileName, data)
		if err != nil {
			return in.fail(ctx, a, "unreadable", "couldn't read the funds statement: "+err.Error(), "")
		}
		var b strings.Builder
		for _, sh := range sheets {
			for _, row := range sh.Rows {
				b.WriteString(strings.Join(row, "\t") + "\n")
			}
		}
		text = []byte(b.String())
	}
	f, err := brokermail.ParseFunds(string(text))
	if err != nil {
		// The code didn't find the closing balance: read it as a document (a model, or the backfill
		// processor, with the balances left in).
		if !statement.IsPDF(data) {
			return in.fail(ctx, a, "unreadable", "couldn't find the closing balance and its date in the funds statement", "")
		}
		return in.processDocument(ctx, a, data, passwords, hint, docread.BrokerLedger, "rules", Options{})
	}
	return in.checkFunds(ctx, a, data, *f, nil)
}

var nseFileRe = regexp.MustCompile(`(?i)^[A-Z0-9]+_(\d{4,6})\.pdf$`)

// nseMembers maps NSE trading member codes to broker slugs (NJ: SEBI registration INB231360539).
var nseMembers = map[string]string{"13605": "nj"}

// checkFunds records a funds balance (read by code or a model) against the funds account it is for.
// doc, when the balance came from a document reading, is saved with the outcome.
func (in *Intake) checkFunds(ctx context.Context, a attachment, data []byte, f brokermail.Funds, doc *docread.Doc) error {
	type fundsAcc struct {
		candidate
		code, broker string
	}
	var accts []fundsAcc
	err := db.AsMember(ctx, in.App, a.household, a.member, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.kind, r.institution, COALESCE(r.last4, ''), f.client_code, f.broker
			FROM account_registry r JOIN broker_funds f ON f.registry_id = r.id WHERE can_manage_registry(r.id) ORDER BY r.id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var x fundsAcc
			if err := rows.Scan(&x.RegistryID, &x.Kind, &x.Institution, &x.Last4, &x.code, &x.broker); err != nil {
				rows.Close()
				return err
			}
			accts = append(accts, x)
		}
		rows.Close()
		return rows.Err()
	})
	if err != nil {
		return err
	}
	var pick []fundsAcc
	if f.ClientCode != "" {
		for _, x := range accts {
			if strings.EqualFold(x.code, f.ClientCode) {
				pick = append(pick, x)
			}
		}
	}
	if len(pick) == 0 {
		names := strings.ToLower(f.Broker + " " + a.headerFrom)
		for _, x := range accts {
			if x.broker != "" && strings.Contains(names, x.broker) {
				pick = append(pick, x)
			}
		}
	}
	if len(pick) == 0 {
		// NSE's weekly balance mail names its file <client code>_<trading member code>.pdf; the member
		// code says which broker it is.
		if m := nseFileRe.FindStringSubmatch(a.fileName); m != nil && nseMembers[m[1]] != "" {
			for _, x := range accts {
				if x.broker == nseMembers[m[1]] {
					pick = append(pick, x)
				}
			}
		}
	}
	if len(pick) != 1 {
		cands := make([]candidate, len(accts))
		for i, x := range accts {
			cands[i] = x.candidate
		}
		reason := "no broker funds account matches the statement; one is made with the broker's first contract note"
		if len(pick) > 1 {
			reason = "several broker funds accounts could be the statement's"
		}
		if doc != nil {
			doc.Status, doc.Note = "failed", reason
			if err := docread.Save(ctx, in.Sys, *doc); err != nil {
				return err
			}
		}
		return in.fail(ctx, a, "unmatched", reason, "", cands...)
	}
	reg := pick[0].RegistryID
	var res *invest.FundsStatementResult
	err = db.InTx(ctx, in.Sys, func(tx pgx.Tx) (err error) {
		res, err = invest.ImportFundsStatement(ctx, tx, invest.FundsStatementRequest{HouseholdID: a.household, ImporterID: a.member,
			FundsRegistryID: reg, FileName: a.fileName, Data: data, AsOf: f.AsOf, ClosingPaise: f.ClosingPaise})
		return
	})
	switch {
	case errors.Is(err, invest.ErrBadDocument), errors.Is(err, invest.ErrNotVisible):
		return in.fail(ctx, a, "unreadable", err.Error(), "")
	case err != nil:
		return err
	}
	detail := map[string]any{"document": "funds_statement", "as_of": res.AsOf, "statement_paise": res.ClosingPaise,
		"books_paise": res.BooksPaise, "mismatch": res.Mismatch}
	if res.AlreadyDone {
		detail["already_imported"] = true
	}
	if doc != nil {
		doc.Status = "checked"
		if res.Mismatch {
			doc.Note = fmt.Sprintf("the books say %d paise on %s", res.BooksPaise, res.AsOf)
		}
		if err := docread.Save(ctx, in.Sys, *doc); err != nil {
			return err
		}
		detail["read_by"] = doc.ReadBy
	}
	return in.imported(ctx, a, detail, &reg)
}

// importAIS reads the tax department's Annual Information Statement (PAN in lower case and the date
// of birth open it) for the member whose PAN it carries, else the recipient, and checks it against
// the books.
func (in *Intake) importAIS(ctx context.Context, a attachment, data []byte, passwords []string, hint string) error {
	text := data
	if statement.IsPDF(data) {
		var err error
		if text, _, err = in.Tools.PDFText(ctx, data, passwords); errors.Is(err, statement.ErrLocked) {
			return in.fail(ctx, a, "locked", in.lockedReason(), hint)
		} else if err != nil {
			return in.fail(ctx, a, "unreadable", "couldn't read the AIS: "+err.Error(), "")
		}
	}
	st, err := ais.Parse(text)
	if errors.Is(err, ais.ErrNotAIS) {
		return in.setStatus(ctx, a, "ignored", map[string]any{"reason": "not an AIS"}, nil, nil)
	}
	if err != nil {
		return in.fail(ctx, a, "unreadable", "couldn't read the AIS: "+err.Error(), "")
	}
	owner := a.member
	if st.PAN != "" {
		owners, err := in.panOwners(ctx, a.household)
		if err != nil {
			return err
		}
		for pan, m := range owners {
			if panMatches(st.PAN, pan) {
				owner = m
			}
		}
	}
	raw := a.rawEvent
	var res *ais.ImportResult
	err = db.InTx(ctx, in.Sys, func(tx pgx.Tx) (err error) {
		res, err = ais.Import(ctx, tx, a.household, owner, data, &raw, st, in.now())
		return
	})
	if err != nil {
		return err
	}
	detail := map[string]any{"document": "ais", "fy": res.FY, "lines": res.Lines, "checks": res.Checks}
	if res.AlreadyDone {
		detail["already_imported"] = true
	}
	if len(st.Warnings) > 0 {
		detail["warnings"] = st.Warnings
	}
	return in.imported(ctx, a, detail, nil)
}
