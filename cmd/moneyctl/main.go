// Command moneyctl is the owner's admin tool: migrations, bootstrap, invites, Splitwise linking,
// statement import and running jobs by hand. It talks to the database directly.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/backup"
	"github.com/kairavsheth/money-agent/backend/config"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invest/cas"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/invest/pnlreport"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/migrate"
	"github.com/kairavsheth/money-agent/backend/rules"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/tax"
	"github.com/kairavsheth/money-agent/backend/taxplan"
)

const usage = `moneyctl <command> [flags]

  migrate                                    apply schema.sql and migrations/
  bootstrap -household NAME -admin NAME      create the household; prints the admin's phone code
  invite -household ID (-name NAME [-role member|admin] [-relation dad -of MEMBER] | -member ID)
                                             one-time code for a new member or another phone
  revoke-device -device ID                   end a device's access (a lost phone, the backfill processor)
  link-splitwise -member ID -composio [-timeout 10m]
                                             link a member's Splitwise through Composio: prints the link to
                                             open, waits until it is allowed, prints the Splitwise user
  link-splitwise -member ID -token-env VAR   link it with a Splitwise Pro API key read from $VAR
  link-splitwise -member ID -mcp-url-env VAR -mcp-key-env VAR [-mcp-auth-header x-api-key]
                                             (legacy) link it through a hand-made MCP gateway URL + key
  unlink-splitwise -member ID                stop syncing a member's Splitwise (deletes the Composio account;
                                             synced data stays)
  set-member-secrets -member ID [-name NAME] [-dob YYYY-MM-DD] [-pan PAN] [-mobile N]
                                             details that open the member's locked statements (needs $SECRETS_KEY)
  import-statement -member ID -account ID [-closing PAISE] [-hint TEXT] [-password PW] FILE
                                             a PDF (locked: tries -password, then passwords from -hint and the
                                             household's details), xlsx, xls or any text export
  import-contract-note -member ID -account ID [-hint TEXT] [-password PW] FILE
                                             a broker contract note (PDF, XML, xlsx, csv, md) into a demat account
  import-cas -member ID [-hint TEXT] [-password PW] FILE
                                             the member's mutual-fund CAS (CAMS / KFintech PDF)
  confirm-instrument -isin ISIN [-class C] [-listed B] [-stt-paid B] [-equity-pct P] [-underlying U] [-fmv-2018 PAISE]
                                             the owner's tax facts for an instrument
  rules-drafts                               list draft tax rule versions
  rules-add-source [-kind K] -title T [-url U] FILE
                                             store a rule's official text
  rules-cite -version ID -source ID -ref REF -quote TEXT
                                             cite the exact passage a draft's value is read from
  rules-golden [-draft ID ...]               run the golden tests (with drafts laid over the approved rules)
  rules-activate -version ID -approver NAME  approve a cited draft
  tax-capital-gains -member ID -fy 2025-26   compute and store a capital-gains run
  set-price -isin ISIN -date YYYY-MM-DD -paise P
                                             a unit price for planning (decimals allowed)
  fetch-amfi -url URL                        record fund NAVs from AMFI's NAV file (off unless asked)
  harvest-plan -member ID [-date D]          gains that can be taken tax-free, and losses that cut tax
  advance-tax -member ID [-date D]           next instalment and the tax on gains realised so far
  filing-pack -member ID -fy 2025-26 [-csv FILE]
  broker-pnl -member ID [-account ID] -fy 2025-26 -file REPORT
                                             the year-end pack (stored as a tax run)
  gmail-link -member ID [-shared] [-label L]  print a Google sign-in URL that links a mailbox (the
                                             member's, or the household's with -shared)
  gmail-mailboxes -household ID              list linked mailboxes and their aliases
  check-assertions -household ID             open "missing transaction" items for balance gaps
  tick                                       run due jobs now (as /tick does)
  decrypt-backup -in FILE -out FILE          decrypt a nightly backup with $BACKUP_KEY
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx := context.Background()
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	if err := run(ctx, cmd, fs, args); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func out(v any) {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	e.Encode(v)
}

// linkComposio starts a Composio link for the member, prints the URL for them to open, and waits
// until Splitwise is linked.
func linkComposio(ctx context.Context, sys *pgxpool.Pool, member int64, timeout time.Duration) error {
	l := &splitwise.Linker{Sys: sys, Composio: splitwise.ComposioFromEnv(os.Getenv)}
	var hh int64
	if err := sys.QueryRow(ctx, `SELECT household_id FROM member WHERE id = $1`, member).Scan(&hh); err != nil {
		return fmt.Errorf("member %d: %w", member, err)
	}
	st, err := l.StartLink(ctx, hh, member)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Open this link (as member %d), sign in to Splitwise and allow access:\n\n  %s\n\nWaiting...\n", member, st.URL)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
		st, err = l.Check(ctx, member)
		if err != nil {
			return err
		}
		if !st.Linking {
			if st.Status == splitwise.StatusActive {
				out(map[string]any{"splitwise_user": st.SplitwiseUser, "splitwise_user_id": st.SplitwiseUserID, "status": st.Status})
				return nil
			}
			return fmt.Errorf("not linked: %s %s", st.Status, st.Reason)
		}
	}
	return fmt.Errorf("gave up after %s; the link stays open: run link-splitwise again or check from the app", timeout)
}

func run(ctx context.Context, cmd string, fs *flag.FlagSet, args []string) error {
	env := config.FromEnv()
	switch cmd {
	case "decrypt-backup":
		in := fs.String("in", "", "")
		dst := fs.String("out", "", "")
		fs.Parse(args)
		key, err := backup.ParseKey(os.Getenv("BACKUP_KEY"))
		if err != nil {
			return err
		}
		data, err := os.ReadFile(*in)
		if err != nil {
			return err
		}
		plain, err := backup.Decrypt(key, data)
		if err != nil {
			return err
		}
		return os.WriteFile(*dst, plain, 0o600)
	}

	sys, app, err := env.Pools(ctx)
	if err != nil {
		return err
	}
	defer sys.Close()
	switch cmd {
	case "migrate":
		applied, err := migrate.Up(ctx, sys)
		out(map[string]any{"applied": applied})
		return err

	case "bootstrap":
		name := fs.String("household", "", "household name")
		admin := fs.String("admin", "", "admin's display name")
		fs.Parse(args)
		if *name == "" || *admin == "" {
			return fmt.Errorf("-household and -admin are required")
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			hh, adminID, err := household.Create(ctx, tx, *name, *admin)
			if err != nil {
				return err
			}
			code, err := household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &adminID})
			if err != nil {
				return err
			}
			out(map[string]any{"household_id": hh, "admin_member_id": adminID, "admin_phone_code": code})
			return nil
		})

	case "invite":
		hh := fs.Int64("household", 0, "")
		name := fs.String("name", "", "")
		role := fs.String("role", "member", "")
		member := fs.Int64("member", 0, "")
		relation := fs.String("relation", "", "who the new member is to -of (dad, mom, wife, ...)")
		of := fs.Int64("of", 0, "member id the relation is relative to")
		fs.Parse(args)
		req := household.InviteRequest{DisplayName: *name, Role: *role, Relation: *relation}
		if *member != 0 {
			req = household.InviteRequest{MemberID: member}
		}
		var by *int64
		if *of != 0 {
			by = of
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			code, err := household.CreateInvite(ctx, tx, *hh, by, req)
			out(map[string]any{"code": code, "expires_in_hours": household.InviteTTL.Hours()})
			return err
		})

	case "revoke-device":
		// Ends a device's access (a lost phone, or the backfill processor once its work is done).
		device := fs.Int64("device", 0, "")
		fs.Parse(args)
		tag, err := sys.Exec(ctx, `UPDATE member_device SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, *device)
		if err != nil {
			return err
		}
		out(map[string]any{"revoked": tag.RowsAffected()})
		return nil

	case "link-splitwise":
		member := fs.Int64("member", 0, "")
		tokenEnv := fs.String("token-env", "", "name of the env var holding the member's Splitwise API key (REST, needs Pro)")
		urlEnv := fs.String("mcp-url-env", "", "name of the env var holding the MCP gateway URL")
		keyEnv := fs.String("mcp-key-env", "", "name of the env var holding the MCP gateway key")
		authHeader := fs.String("mcp-auth-header", splitwise.DefaultMCPAuthHeader, "header the gateway key goes in (Authorization sends Bearer)")
		viaComposio := fs.Bool("composio", false, "link through the deployment's Composio project (needs $COMPOSIO_API_KEY and $COMPOSIO_SPLITWISE_AUTH_CONFIG_ID)")
		timeout := fs.Duration("timeout", 10*time.Minute, "-composio: how long to wait for the member to allow access")
		fs.Parse(args)
		if *viaComposio {
			if *tokenEnv != "" || *urlEnv != "" || *keyEnv != "" {
				return fmt.Errorf("-composio takes no -token-env or -mcp-* flags")
			}
			return linkComposio(ctx, sys, *member, *timeout)
		}
		t := splitwise.Transport{Kind: splitwise.TransportREST, TokenEnv: *tokenEnv}
		if *urlEnv != "" || *keyEnv != "" {
			if *tokenEnv != "" {
				return fmt.Errorf("use either -token-env or -mcp-url-env/-mcp-key-env, not both")
			}
			t = splitwise.Transport{Kind: splitwise.TransportMCP, URLEnv: *urlEnv, KeyEnv: *keyEnv, AuthHeader: *authHeader}
		}
		if err := t.Validate(); err != nil {
			return err
		}
		api, err := splitwise.NewAPI(t, *member, os.Getenv("SPLITWISE_BASE_URL"), os.Getenv)
		if err != nil {
			return err
		}
		u, err := api.CurrentUser(ctx)
		if err != nil {
			return err
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			var hh int64
			if err := tx.QueryRow(ctx, `SELECT household_id FROM member WHERE id = $1`, *member).Scan(&hh); err != nil {
				return fmt.Errorf("member %d: %w", *member, err)
			}
			out(map[string]any{"splitwise_user": u.Name(), "splitwise_user_id": u.ID})
			return splitwise.Link(ctx, tx, hh, *member, u.ID, t.String())
		})

	case "unlink-splitwise":
		member := fs.Int64("member", 0, "")
		fs.Parse(args)
		l := &splitwise.Linker{Sys: sys, Composio: splitwise.ComposioFromEnv(os.Getenv)}
		st, err := l.Unlink(ctx, *member)
		if err != nil {
			return err
		}
		out(st)
		return nil

	case "set-member-secrets":
		member := fs.Int64("member", 0, "")
		var id secrets.Identity
		fs.StringVar(&id.LegalName, "name", "", "legal name as the bank has it")
		fs.StringVar(&id.DOB, "dob", "", "date of birth, YYYY-MM-DD")
		fs.StringVar(&id.PAN, "pan", "", "")
		fs.StringVar(&id.Mobile, "mobile", "", "registered mobile number")
		fs.Parse(args)
		key, err := config.SecretsKey()
		if err != nil {
			return err
		}
		if key == nil {
			return fmt.Errorf("SECRETS_KEY is not set")
		}
		if err := secrets.Save(ctx, sys, key, *member, id); err != nil {
			return err
		}
		out(map[string]any{"member": *member, "saved": true})
		return nil

	case "import-statement":
		member := fs.Int64("member", 0, "")
		account := fs.Int64("account", 0, "account registry id")
		closing := fs.Int64("closing", 0, "closing balance in paise, when the statement prints none")
		hint := fs.String("hint", "", "the email's description of the PDF password")
		password := fs.String("password", "", "the PDF password, when known")
		fs.Parse(args)
		if fs.NArg() != 1 || app == nil {
			return fmt.Errorf("give one statement file; APP_DATABASE_URL must be set (imports run as the member)")
		}
		data, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		var hh int64
		if err := sys.QueryRow(ctx, `SELECT household_id FROM member WHERE id = $1`, *member).Scan(&hh); err != nil {
			return fmt.Errorf("member %d: %w", *member, err)
		}
		req := ingest.ImportRequest{HouseholdID: hh, MemberID: *member, RegistryID: *account,
			FileName: fs.Arg(0), Data: data}
		opt := statement.ReadOptions{Docling: config.Docling()}
		if *password != "" {
			opt.Passwords = append(opt.Passwords, *password)
		}
		if key, err := config.SecretsKey(); err != nil {
			return err
		} else if key != nil && statement.IsPDF(data) {
			ids, err := secrets.Household(ctx, sys, key, hh, *member)
			if err != nil {
				return err
			}
			opt.Passwords = append(opt.Passwords, secrets.Passwords(*hint, ids...)...)
		}
		if req.Statement, err = ingest.ReadStatement(ctx, data, opt); err != nil {
			return err
		}
		if *closing != 0 {
			req.ClosingBalance = closing
		}
		var res ingest.ImportResult
		if err := db.AsMember(ctx, app, hh, *member, func(tx pgx.Tx) (err error) {
			res, err = ingest.ImportStatement(ctx, tx, req)
			return
		}); err != nil {
			return err
		}
		out(res)
		return nil

	case "import-contract-note":
		member := fs.Int64("member", 0, "the importing member")
		account := fs.Int64("account", 0, "the demat account's registry id")
		hint := fs.String("hint", "", "the email's description of the PDF password")
		password := fs.String("password", "", "the PDF password, when known")
		fs.Parse(args)
		if fs.NArg() != 1 {
			return fmt.Errorf("give one contract-note file")
		}
		data, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		hh, _, pan, pws, err := investContext(ctx, sys, *member, *account, *hint, *password, data)
		if err != nil {
			return err
		}
		var file *contractnote.File
		if statement.IsPDF(data) {
			file, err = contractnote.ParsePDF(ctx, data, pws, statement.PDFTools{}, config.Docling())
		} else {
			file, err = contractnote.ParseFile(fs.Arg(0), data)
		}
		if err != nil {
			return err
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			res, err := invest.ImportContractNotes(ctx, tx, invest.ContractNoteRequest{HouseholdID: hh, ImporterID: *member,
				RegistryID: *account, OwnerPAN: pan, FileName: fs.Arg(0), Data: data, File: file, IsPDF: statement.IsPDF(data)})
			out(res)
			return err
		})

	case "import-cas":
		member := fs.Int64("member", 0, "the investor (the CAS's PAN holder)")
		hint := fs.String("hint", "", "the email's description of the PDF password")
		password := fs.String("password", "", "the PDF password, when known")
		fs.Parse(args)
		if fs.NArg() != 1 {
			return fmt.Errorf("give one CAS file")
		}
		data, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		hh, _, pan, pws, err := investContext(ctx, sys, *member, 0, *hint, *password, data)
		if err != nil {
			return err
		}
		st, _, err := cas.Read(ctx, data, pws, statement.PDFTools{})
		if err != nil {
			return err
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			res, err := invest.ImportCAS(ctx, tx, invest.CASRequest{HouseholdID: hh, ImporterID: *member, OwnerID: *member,
				OwnerPAN: pan, FileName: fs.Arg(0), Data: data, Statement: st})
			out(res)
			return err
		})

	case "confirm-instrument":
		isin := fs.String("isin", "", "")
		var u invest.FactsUpdate
		class := fs.String("class", "", "asset class, e.g. equity_share, equity_mf, debt_mf, gold_etf")
		listed := fs.String("listed", "", "true or false")
		stt := fs.String("stt-paid", "", "true or false")
		equity := fs.String("equity-pct", "", "domestic equity share of a fund, percent")
		underlying := fs.String("underlying", "", "equity, debt, gold, silver, international, mixed")
		fmv := fs.Int64("fmv-2018", -1, "fair market value on 31 Jan 2018, paise per unit")
		fs.Parse(args)
		str := func(s string) *string {
			if s == "" {
				return nil
			}
			return &s
		}
		boolean := func(s string) (*bool, error) {
			if s == "" {
				return nil, nil
			}
			b, err := strconv.ParseBool(s)
			return &b, err
		}
		var err error
		u.AssetClass, u.EquityPct, u.Underlying = str(*class), str(*equity), str(*underlying)
		if u.Listed, err = boolean(*listed); err != nil {
			return err
		}
		if u.STTPaid, err = boolean(*stt); err != nil {
			return err
		}
		if *fmv >= 0 {
			u.FMV2018 = fmv
		}
		if err := db.InTx(ctx, sys, func(tx pgx.Tx) error { return invest.ConfirmFacts(ctx, tx, *isin, u) }); err != nil {
			return err
		}
		out(map[string]any{"isin": *isin, "facts_source": "owner"})
		return nil

	case "rules-drafts":
		ds, err := rules.Drafts(ctx, sys)
		out(ds)
		return err

	case "rules-add-source":
		kind := fs.String("kind", "act", "act, notification, circular, ...")
		title := fs.String("title", "", "")
		url := fs.String("url", "", "")
		fs.Parse(args)
		if fs.NArg() != 1 {
			return fmt.Errorf("give the file holding the source's official text")
		}
		text, err := os.ReadFile(fs.Arg(0))
		if err != nil {
			return err
		}
		id, err := rules.AddSource(ctx, sys, *kind, *title, *url, string(text))
		out(map[string]any{"source_id": id})
		return err

	case "rules-cite":
		version := fs.Int64("version", 0, "draft rule_version id")
		source := fs.Int64("source", 0, "rule_source id")
		ref := fs.String("ref", "", "section, e.g. \"s.112A(1)\"")
		quote := fs.String("quote", "", "the exact passage the value is read from")
		fs.Parse(args)
		if err := rules.Cite(ctx, sys, *version, *source, *ref, *quote); err != nil {
			return err
		}
		out(map[string]any{"version": *version, "cited": true})
		return nil

	case "rules-golden":
		var drafts int64Slice
		fs.Var(&drafts, "draft", "draft rule_version id to lay over the approved rules (repeatable)")
		fs.Parse(args)
		var set tax.Rules = tax.DBRules{Q: sys}
		if len(drafts) > 0 {
			set = rules.Proposed{Q: sys, Drafts: drafts}
		}
		res, err := rules.RunGolden(ctx, sys, set)
		out(res)
		return err

	case "rules-activate":
		version := fs.Int64("version", 0, "draft rule_version id")
		approver := fs.String("approver", "", "who approves it")
		fs.Parse(args)
		if err := rules.Activate(ctx, sys, *version, *approver); err != nil {
			return err
		}
		out(map[string]any{"version": *version, "status": "approved"})
		return nil

	case "tax-capital-gains":
		member := fs.Int64("member", 0, "the taxpayer")
		fy := fs.String("fy", "", "financial year, e.g. 2025-26")
		fs.Parse(args)
		var hh int64
		if err := sys.QueryRow(ctx, `SELECT household_id FROM member WHERE id = $1`, *member).Scan(&hh); err != nil {
			return fmt.Errorf("member %d: %w", *member, err)
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			run, err := tax.RunCapitalGains(ctx, tx, hh, *member, *fy)
			out(run)
			return err
		})

	case "set-price":
		isin := fs.String("isin", "", "")
		asOf := fs.String("date", "", "YYYY-MM-DD")
		price := fs.String("paise", "", "price per unit in paise, decimals allowed")
		fs.Parse(args)
		on, err := time.Parse("2006-01-02", *asOf)
		if err != nil {
			return fmt.Errorf("-date must be YYYY-MM-DD")
		}
		if err := db.InTx(ctx, sys, func(tx pgx.Tx) error { return invest.SetPrice(ctx, tx, *isin, on, *price) }); err != nil {
			return err
		}
		out(map[string]any{"isin": *isin, "as_of": *asOf, "price_paise": *price})
		return nil

	case "fetch-amfi":
		url := fs.String("url", "", "the NAV file's URL (AMFI's is "+invest.AMFIURL+")")
		fs.Parse(args)
		if *url == "" {
			return fmt.Errorf("give -url: fetching from AMFI is off until it is approved as a network destination")
		}
		data, err := invest.FetchAMFI(ctx, &http.Client{Timeout: time.Minute}, *url)
		if err != nil {
			return err
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			n, err := invest.RecordAMFI(ctx, tx, data)
			out(map[string]any{"prices": n})
			return err
		})

	case "harvest-plan":
		member := fs.Int64("member", 0, "")
		on := fs.String("date", "", "YYYY-MM-DD (default today, IST)")
		fs.Parse(args)
		hh, day, err := memberDay(ctx, sys, *member, *on)
		if err != nil {
			return err
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			p, err := taxplan.Plan(ctx, tx, hh, *member, day)
			out(p)
			return err
		})

	case "advance-tax":
		member := fs.Int64("member", 0, "")
		on := fs.String("date", "", "YYYY-MM-DD (default today, IST)")
		fs.Parse(args)
		hh, day, err := memberDay(ctx, sys, *member, *on)
		if err != nil {
			return err
		}
		from, _, _ := tax.ParseFY(tax.FYLabel(day))
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			ds, err := tax.LoadDisposals(ctx, tx, hh, *member, from, day)
			if err != nil {
				return err
			}
			st, err := tax.AdvanceTax(ctx, tax.DBRules{Q: tx}, day, ds)
			out(st)
			return err
		})

	case "filing-pack":
		member := fs.Int64("member", 0, "")
		fy := fs.String("fy", "", "financial year, e.g. 2025-26")
		csvPath := fs.String("csv", "", "also write the capital-gains schedule as CSV here")
		fs.Parse(args)
		hh, _, err := memberDay(ctx, sys, *member, "")
		if err != nil {
			return err
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			p, err := taxplan.FilingPack(ctx, tx, hh, *member, *fy)
			if err != nil {
				return err
			}
			if *csvPath != "" {
				f, err := os.Create(*csvPath)
				if err != nil {
					return err
				}
				defer f.Close()
				if err := p.WriteScheduleCSV(f); err != nil {
					return err
				}
			}
			out(p)
			return nil
		})

	case "broker-pnl":
		member := fs.Int64("member", 0, "")
		account := fs.Int64("account", 0, "demat account (registry id); 0 compares all the owner's sales")
		fy := fs.String("fy", "", "financial year, e.g. 2025-26")
		file := fs.String("file", "", "the broker's realised P&L report (csv, xlsx or xls)")
		fs.Parse(args)
		data, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		rep, err := pnlreport.Parse(*file, data)
		if err != nil {
			return err
		}
		hh, owner, _, _, err := investContext(ctx, sys, *member, *account, "", "", nil)
		if err != nil {
			return err
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			r, err := taxplan.ReconcileBroker(ctx, tx, hh, owner, *account, *fy, rep)
			out(r)
			return err
		})

	case "gmail-link":
		member := fs.Int64("member", 0, "who signs in (and whose mail it is, unless -shared)")
		shared := fs.Bool("shared", false, "the household's mailbox")
		label := fs.String("label", "", "")
		fs.Parse(args)
		var hh int64
		if err := sys.QueryRow(ctx, `SELECT household_id FROM member WHERE id = $1`, *member).Scan(&hh); err != nil {
			return fmt.Errorf("member %d: %w", *member, err)
		}
		skey, err := config.SecretsKey()
		if err != nil {
			return err
		}
		url, err := config.Gmail(sys, skey).Start(ctx, hh, *member, gmail.LinkRequest{Shared: *shared, Label: *label})
		if err != nil {
			return err
		}
		out(map[string]any{"open_within_30_minutes": url})
		return nil

	case "gmail-mailboxes":
		hh := fs.Int64("household", 0, "")
		fs.Parse(args)
		ms, err := (&gmail.Linker{Sys: sys}).List(ctx, *hh)
		out(ms)
		return err

	case "check-assertions":
		hh := fs.Int64("household", 0, "")
		fs.Parse(args)
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			gaps, err := ledger.CheckAssertions(ctx, tx, *hh)
			out(map[string]any{"gaps": gaps})
			return err
		})

	case "tick":
		r := config.Runner(env, sys, app, slog.Default())
		r.Budget = 10 * time.Minute
		res, err := r.Run(ctx)
		out(res)
		return err
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %q", cmd)
}

// investContext finds a member's household, the demat account's legal owner (when an account is
// given), the owner's stored PAN and the passwords to try on a locked PDF.
func investContext(ctx context.Context, sys *pgxpool.Pool, member, account int64, hint, password string, data []byte) (hh, owner int64, pan string, pws []string, err error) {
	if err = sys.QueryRow(ctx, `SELECT household_id FROM member WHERE id = $1`, member).Scan(&hh); err != nil {
		return 0, 0, "", nil, fmt.Errorf("member %d: %w", member, err)
	}
	owner = member
	if account != 0 {
		if err = sys.QueryRow(ctx, `SELECT legal_owner_member_id FROM account_registry WHERE id = $1 AND household_id = $2`,
			account, hh).Scan(&owner); err != nil {
			return 0, 0, "", nil, fmt.Errorf("account %d: %w", account, err)
		}
	}
	if password != "" {
		pws = append(pws, password)
	}
	key, err := config.SecretsKey()
	if err != nil || key == nil {
		return hh, owner, "", pws, err
	}
	ids, err := secrets.Household(ctx, sys, key, hh, owner)
	if err != nil {
		return 0, 0, "", nil, err
	}
	if statement.IsPDF(data) {
		pws = append(pws, secrets.Passwords(hint, ids...)...)
	}
	var sealed []byte
	switch err := sys.QueryRow(ctx, `SELECT sealed FROM member_secret WHERE member_id = $1`, owner).Scan(&sealed); {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return 0, 0, "", nil, err
	default:
		id, err := secrets.Open(key, owner, sealed)
		if err != nil {
			return 0, 0, "", nil, err
		}
		pan = id.PAN
	}
	return hh, owner, pan, pws, nil
}

type int64Slice []int64

func (s *int64Slice) String() string { return fmt.Sprint(*s) }
func (s *int64Slice) Set(v string) error {
	n, err := strconv.ParseInt(v, 10, 64)
	if err == nil {
		*s = append(*s, n)
	}
	return err
}

// memberDay finds a member's household and a day (YYYY-MM-DD, or today in IST).
func memberDay(ctx context.Context, sys *pgxpool.Pool, member int64, on string) (int64, time.Time, error) {
	var hh int64
	if err := sys.QueryRow(ctx, `SELECT household_id FROM member WHERE id = $1`, member).Scan(&hh); err != nil {
		return 0, time.Time{}, fmt.Errorf("member %d: %w", member, err)
	}
	if on == "" {
		y, m, d := time.Now().In(taxplan.IST).Date()
		return hh, time.Date(y, m, d, 0, 0, 0, 0, time.UTC), nil
	}
	day, err := time.Parse("2006-01-02", on)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("-date must be YYYY-MM-DD")
	}
	return hh, day, nil
}
