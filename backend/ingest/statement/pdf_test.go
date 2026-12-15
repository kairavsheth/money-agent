package statement

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The PDFs are synthetic, made by testdata/statements/make_pdfs.py.

func needPoppler(t *testing.T) {
	t.Helper()
	for _, c := range []string{"pdftotext", "pdftocairo"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("%s not installed (apt install poppler-utils)", c)
		}
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "statements", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReadPDF(t *testing.T) {
	needPoppler(t)
	ctx := context.Background()
	want := []int64{8500000, -45050, -200000, -184900, -500000, 31200}

	st, err := Read(ctx, fixture(t, "bank_nov.pdf"), ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !eq(amounts(st), want) || st.Entity != "XXXXXXXX2210" || st.Source != "pdf-text" || st.Layout != "fixed-width" {
		t.Fatalf("got %v entity %q source %q layout %q", amounts(st), st.Entity, st.Source, st.Layout)
	}
	if st.Balances.Opening == nil || *st.Balances.Opening != 5000000 || *st.Balances.Closing != 12601250 {
		t.Fatalf("balances %+v", st.Balances)
	}
	if p := Check(st); len(p) != 0 {
		t.Fatalf("check: %v", p)
	}

	locked := fixture(t, "bank_nov_locked.pdf")
	if _, err := Read(ctx, locked, ReadOptions{Passwords: []string{"x", "ABCDE1234F"}}); !errors.Is(err, ErrLocked) {
		t.Fatalf("wrong passwords: %v", err)
	}
	st, err = Read(ctx, locked, ReadOptions{Passwords: []string{"ABCDE1234F", "01011990"}})
	if err != nil || !eq(amounts(st), want) {
		t.Fatalf("locked: %v %v", err, st)
	}

	// The PAN is the owner password here, not the open one (as in NSE's balance mails).
	st, err = Read(ctx, fixture(t, "bank_nov_ownerpw.pdf"), ReadOptions{Passwords: []string{"01011990", "ABCDE1234F"}})
	if err != nil || !eq(amounts(st), want) {
		t.Fatalf("owner password: %v %v", err, st)
	}

	card, err := Read(ctx, fixture(t, "card_nov_locked.pdf"), ReadOptions{Passwords: []string{"kair0101"}})
	if err != nil {
		t.Fatal(err)
	}
	if !eq(amounts(card), []int64{-149900, -34950, 1000000, -64900}) || Last4(card.Entity) != "4417" {
		t.Fatalf("card %v entity %q", amounts(card), card.Entity)
	}
	if p := Check(card); len(p) != 0 {
		t.Fatalf("card check: %v", p)
	}
}

func TestUnlock(t *testing.T) {
	needPoppler(t)
	ctx := context.Background()
	plain, err := PDFTools{}.Unlock(ctx, fixture(t, "card_nov_locked.pdf"), "kair0101")
	if err != nil {
		t.Fatal(err)
	}
	text, pw, err := PDFTools{}.PDFText(ctx, plain, nil)
	if err != nil || pw != "" || !strings.Contains(string(text), "NETFLIX.COM") {
		t.Fatalf("unlocked copy: %v %q", err, pw)
	}

	plain, err = PDFTools{}.Unlock(ctx, fixture(t, "bank_nov_ownerpw.pdf"), "ABCDE1234F")
	if err != nil {
		t.Fatal(err)
	}
	if _, pw, err := (PDFTools{}).PDFText(ctx, plain, nil); err != nil || pw != "" {
		t.Fatalf("unlocked owner-password copy: %v %q", err, pw)
	}
}

const doclingMD = `## SYNTHETIC BANK LTD

Account Number : XXXXXXXX2210

Statement Period : 01/11/2026 to 30/11/2026

| Date       | Narration                      | Chq./Ref.No.   | Withdrawal Amt.   | Deposit Amt.   | Closing Balance   |
|------------|--------------------------------|----------------|-------------------|----------------|-------------------|
| 02/11/2026 | NEFT CR-ACME CORP-SALARY NOV   | N306260012345  |                   | 85,000.00      | 1,35,000.00       |
| 03/11/2026 | UPI/403011111111/Zepto         | 403011111111   | 450.50            |                | 1,34,549.50       |
| 05/11/2026 | ATM WDL MUMBAI FORT            | 000000000000   | 2,000.00          |                | 1,32,549.50       |
`

// A text layer that misreads (here: a balance that lost a digit, so the balances do not chain) sends the PDF to docling, whose reading is kept because it adds up.
func TestReadPDFFallsBackToDocling(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "pdftotext")
	garbled := "Account Number : XXXXXXXX2210\n" +
		"Date        Narration            Withdrawal    Deposit     Balance\n" +
		"02/11/2026  SALARY                             85,000.00   1,35,000.00\n" +
		"03/11/2026  ZEPTO                 450.50                   34,549.50\n" +
		"05/11/2026  ATM                   2,000.00                 1,32,549.50\n"
	os.WriteFile(filepath.Join(dir, "out.txt"), []byte(garbled), 0o600)
	os.WriteFile(fake, []byte("#!/bin/sh\ncat "+filepath.Join(dir, "out.txt")+"\n"), 0o700)

	var gotAuth, gotFormat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotFormat = r.FormValue("to_formats")
		f, _, err := r.FormFile("files")
		if err != nil || r.URL.Path != "/v1/convert/file" {
			http.Error(w, "bad request", 400)
			return
		}
		io.ReadAll(f)
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "document": map[string]any{"md_content": doclingMD}})
	}))
	defer srv.Close()

	d := &Docling{URL: srv.URL, Token: func(context.Context, string) (string, error) { return "tok", nil }}
	st, err := Read(context.Background(), []byte("%PDF-1.7 synthetic"), ReadOptions{Tools: PDFTools{PDFToText: fake}, Docling: d})
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != "docling" || !eq(amounts(st), []int64{8500000, -45050, -200000}) || st.Entity != "XXXXXXXX2210" {
		t.Fatalf("source %q amounts %v entity %q warnings %v", st.Source, amounts(st), st.Entity, st.Warnings)
	}
	if gotAuth != "Bearer tok" || gotFormat != "md" {
		t.Fatalf("request auth %q format %q", gotAuth, gotFormat)
	}

	// Without docling the text layer's reading is kept, with the inconsistency as a warning.
	st, err = Read(context.Background(), []byte("%PDF-1.7 synthetic"), ReadOptions{Tools: PDFTools{PDFToText: fake}})
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != "pdf-text" || len(st.Warnings) == 0 {
		t.Fatalf("source %q warnings %v", st.Source, st.Warnings)
	}
}
