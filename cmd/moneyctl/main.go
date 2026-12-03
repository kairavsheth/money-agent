// Command moneyctl is the owner's admin tool: migrations, bootstrap, invites, Splitwise linking,
// statement import and running jobs by hand. It talks to the database directly.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/backup"
	"github.com/kairavsheth/money-agent/backend/config"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/migrate"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

const usage = `moneyctl <command> [flags]

  migrate                                    apply schema.sql and migrations/
  bootstrap -household NAME -admin NAME      create the household; prints the admin's phone code
  invite -household ID (-name NAME [-role member|admin] | -member ID)
                                             one-time code for a new member or another phone
  link-splitwise -member ID -token-env VAR   link a member's Splitwise (API key read from $VAR)
  set-member-secrets -member ID [-name NAME] [-dob YYYY-MM-DD] [-pan PAN] [-mobile N]
                                             details that open the member's locked statements (needs $SECRETS_KEY)
  import-statement -member ID -account ID [-closing PAISE] [-hint TEXT] [-password PW] FILE
                                             a PDF (locked: tries -password, then passwords from -hint and the
                                             household's details), xlsx, xls or any text export
  add-email-route -member ID -address ADDR   mail sent to ADDR (via the Email Worker) belongs to this member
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
		fs.Parse(args)
		req := household.InviteRequest{DisplayName: *name, Role: *role}
		if *member != 0 {
			req = household.InviteRequest{MemberID: member}
		}
		return db.InTx(ctx, sys, func(tx pgx.Tx) error {
			code, err := household.CreateInvite(ctx, tx, *hh, nil, req)
			out(map[string]any{"code": code, "expires_in_hours": household.InviteTTL.Hours()})
			return err
		})

	case "link-splitwise":
		member := fs.Int64("member", 0, "")
		tokenEnv := fs.String("token-env", "", "name of the env var holding the member's Splitwise API key")
		fs.Parse(args)
		tok := os.Getenv(*tokenEnv)
		if tok == "" {
			return fmt.Errorf("$%s is empty", *tokenEnv)
		}
		api := &splitwise.Client{BaseURL: os.Getenv("SPLITWISE_BASE_URL"), Token: tok}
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
			return splitwise.Link(ctx, tx, hh, *member, u.ID, *tokenEnv)
		})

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

	case "add-email-route":
		member := fs.Int64("member", 0, "")
		address := fs.String("address", "", "recipient address on the owner's domain")
		fs.Parse(args)
		if err := email.AddRoute(ctx, sys, *member, *address); err != nil {
			return err
		}
		out(map[string]any{"member_id": *member, "address": *address})
		return nil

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
