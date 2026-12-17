package statement

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// PDF statements. Banks email statements as PDFs, usually locked with a password built from the
// holder's details (date of birth, PAN, name and so on). Poppler's pdftotext reads the text layer in
// layout mode, which comes out as column-aligned text that Parse already handles. A PDF whose text
// layer does not parse, or parses into figures that do not add up, can go to a docling converter
// (see Docling) for Markdown tables instead.

// ErrLocked is returned (wrapped) when none of the passwords opens a PDF.
var ErrLocked = errors.New("the PDF is password-protected and none of the passwords opened it")

// PDFTools names the poppler commands. Empty fields mean the command of that name on PATH.
type PDFTools struct {
	PDFToText  string
	PDFToCairo string
}

func (t PDFTools) text() string {
	if t.PDFToText != "" {
		return t.PDFToText
	}
	return "pdftotext"
}

func (t PDFTools) cairo() string {
	if t.PDFToCairo != "" {
		return t.PDFToCairo
	}
	return "pdftocairo"
}

// IsPDF reports whether data is a PDF file.
func IsPDF(data []byte) bool {
	head := data[:min(len(data), 1024)]
	return bytes.Contains(head, []byte("%PDF-"))
}

// withTemp writes data to a private temporary file for the poppler commands, which read files only.
func withTemp(data []byte, fn func(dir, path string) error) error {
	dir, err := os.MkdirTemp("", "stmt-pdf-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return fn(dir, path)
}

// pwFlags gives the poppler flags to try a password with: first as the user (open) password, then
// as the owner password. Some senders lock with a random open password and put the documented one
// (e.g. NSE's funds and securities balance mail, which says "your PAN") in the owner slot; poppler
// opens the file with either.
func pwFlags(pw string) [][]string {
	if pw == "" {
		return [][]string{nil}
	}
	return [][]string{{"-upw", pw}, {"-opw", pw}}
}

// PDFText returns the PDF's text layer in layout mode and the password that opened it ("" when it
// needed none). An unlocked PDF is opened without trying any password; a locked one tries each
// password in order.
func (t PDFTools) PDFText(ctx context.Context, data []byte, passwords []string) (text []byte, password string, err error) {
	err = withTemp(data, func(_, path string) error {
		tried := map[string]bool{}
		for _, pw := range append([]string{""}, passwords...) {
			if tried[pw] {
				continue
			}
			tried[pw] = true
			for _, flag := range pwFlags(pw) {
				args := append([]string{"-layout", "-enc", "UTF-8"}, flag...)
				var out, stderr bytes.Buffer
				cmd := exec.CommandContext(ctx, t.text(), append(args, path, "-")...)
				cmd.Stdout, cmd.Stderr = &out, &stderr
				runErr := cmd.Run()
				if runErr == nil {
					text, password = out.Bytes(), pw
					return nil
				}
				if !strings.Contains(strings.ToLower(stderr.String()), "password") {
					return fmt.Errorf("%w: pdftotext: %v: %s", ErrNotAStatement, runErr, strings.TrimSpace(stderr.String()))
				}
			}
		}
		return ErrLocked
	})
	return text, password, err
}

// Unlock returns a copy of the PDF without its password, for a converter that cannot open locked
// files. The copy is rewritten through cairo, so the text stays text.
func (t PDFTools) Unlock(ctx context.Context, data []byte, password string) ([]byte, error) {
	if password == "" {
		return data, nil
	}
	var res []byte
	err := withTemp(data, func(dir, path string) error {
		dst := filepath.Join(dir, "out.pdf")
		var runErr error
		var stderr bytes.Buffer
		for _, flag := range pwFlags(password) {
			stderr.Reset()
			cmd := exec.CommandContext(ctx, t.cairo(), append(append([]string{"-pdf"}, flag...), path, dst)...)
			cmd.Stderr = &stderr
			if runErr = cmd.Run(); runErr == nil {
				break
			}
		}
		if runErr != nil {
			return fmt.Errorf("pdftocairo: %v: %s", runErr, strings.TrimSpace(stderr.String()))
		}
		var err error
		res, err = os.ReadFile(dst)
		return err
	})
	return res, err
}

// ReadOptions configure Read.
type ReadOptions struct {
	// Passwords to try, most likely first, on a locked PDF.
	Passwords []string
	Tools     PDFTools
	// Docling, when set, converts a PDF whose text layer does not give a consistent statement.
	Docling *Docling
}

// Read parses any supported statement file: a PDF (locked or not), a workbook, an HTML table or a
// text export. For a PDF the text layer is tried first; when that fails to parse or its figures do
// not add up (see Check), the PDF goes to docling when configured, and whichever reading is
// consistent wins.
func Read(ctx context.Context, data []byte, opt ReadOptions) (*Statement, error) {
	if !IsPDF(data) {
		return ParseFile(data)
	}
	text, pw, err := opt.Tools.PDFText(ctx, data, opt.Passwords)
	if err != nil {
		return nil, err
	}
	// A combined statement (one file, several accounts): each account's section is read on its own.
	accounts := AccountsIn(text)
	if accounts > 1 {
		if parts := parseTextParts(text); parts != nil {
			parts[0].Parts = parts[1:]
			return parts[0], nil
		}
	}
	st, parseErr := Parse(text)
	if parseErr == nil {
		st.Source = "pdf-text"
		if accounts > 1 {
			st.Accounts = accounts
		}
		if len(Check(st)) == 0 {
			return st, nil
		}
	}
	if opt.Docling == nil {
		if parseErr != nil {
			return nil, fmt.Errorf("%w (from the PDF's text layer; no docling converter is configured)", parseErr)
		}
		st.Warnings = append(st.Warnings, Check(st)...)
		return st, nil
	}
	plain, err := opt.Tools.Unlock(ctx, data, pw)
	if err == nil {
		var md []byte
		if md, err = opt.Docling.Markdown(ctx, plain); err == nil {
			// A combined statement: one section per account, each read on its own.
			if parts := parseParts(md); parts != nil {
				parts[0].Parts = parts[1:]
				return parts[0], nil
			}
			var dst *Statement
			if dst, err = Parse(md); err == nil {
				dst.Source = "docling"
				// The text layer counts the accounts too: a reading of one account of two is a part,
				// however it was converted.
				if n := max(accounts, AccountsIn(md)); n > 1 {
					dst.Accounts = n
				}
				problems := Check(dst)
				if len(problems) == 0 || st == nil {
					dst.Warnings = append(dst.Warnings, problems...)
					return dst, nil
				}
			}
		}
	}
	if errors.Is(err, ErrDoclingBusy) {
		// Try again later rather than settle for a reading that doesn't add up (or none).
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("%w; docling: %v", parseErr, err)
	}
	st.Warnings = append(st.Warnings, Check(st)...)
	if err != nil {
		st.Warnings = append(st.Warnings, "docling could not read it either: "+err.Error())
	} else {
		st.Warnings = append(st.Warnings, "docling's reading did not add up either; kept the text layer's")
	}
	return st, nil
}

// Check lists the ways a parsed statement contradicts itself: a running balance that does not follow
// from the previous one, or a summary whose opening plus the transactions is not its closing. A
// statement whose layout was misread nearly always fails one of these.
func Check(st *Statement) []string {
	var problems []string
	tx := st.Transactions
	// Balances print as the holder sees them on a bank account (balance + amount) or as the amount
	// owed on a card (balance - amount); one of the two must hold on every line.
	plus, minus := 0, 0
	for i := 1; i < len(tx); i++ {
		a, b := tx[i-1].Balance, tx[i].Balance
		if a == nil || b == nil {
			continue
		}
		if *b != *a+tx[i].Paise {
			plus++
		}
		if *b != *a-tx[i].Paise {
			minus++
		}
	}
	breaks := min(plus, minus)
	if breaks > 0 {
		problems = append(problems, fmt.Sprintf("the running balance does not follow from the amounts on %d line(s)", breaks))
	}
	if o, c := st.Balances.Opening, st.Balances.Closing; o != nil && c != nil {
		var net int64
		for _, t := range tx {
			net += t.Paise
		}
		// A card's summary counts what is owed, so its sign runs the other way; card totals are also
		// rounded to the rupee.
		if min(abs(*c-(*o+net)), abs(*c-(*o-net))) > 99 {
			problems = append(problems, "the summary's opening balance plus the transactions is not its closing balance")
		}
	}
	if read := 1 + len(st.Parts); st.Accounts > read {
		problems = append(problems, fmt.Sprintf("the file holds %d accounts but only %d was read", st.Accounts, read))
	}
	return problems
}
