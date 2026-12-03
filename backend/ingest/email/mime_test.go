package email

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime/quotedprintable"
	"os"
	"strings"
	"testing"
	"time"
)

// mail builds a synthetic message. parts are MIME parts already written with their headers.
func buildMail(from, subject string, parts ...string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\nTo: kairav@gmail.example\r\nSubject: %s\r\nMessage-ID: <%s@mail.example>\r\n", from, subject, strings.ReplaceAll(subject, " ", "."))
	b.WriteString("Date: Mon, 01 Dec 2025 09:15:00 +0530\r\nMIME-Version: 1.0\r\n")
	if len(parts) == 1 {
		b.WriteString(parts[0])
		return b.Bytes()
	}
	b.WriteString("Content-Type: multipart/mixed; boundary=\"outer\"\r\n\r\npreamble\r\n")
	for _, p := range parts {
		b.WriteString("--outer\r\n" + p + "\r\n")
	}
	b.WriteString("--outer--\r\n")
	return b.Bytes()
}

func textPart(s string) string {
	return "Content-Type: text/plain; charset=utf-8\r\n\r\n" + s
}

func htmlPartQP(s string) string {
	var b bytes.Buffer
	w := quotedprintable.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return "Content-Type: text/html; charset=\"UTF-8\"\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" + b.String()
}

func filePart(name, ctype string, data []byte) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var lines []string
	for len(enc) > 76 {
		lines, enc = append(lines, enc[:76]), enc[76:]
	}
	lines = append(lines, enc)
	return fmt.Sprintf("Content-Type: %s; name=\"%s\"\r\nContent-Disposition: attachment; filename=\"%s\"\r\nContent-Transfer-Encoding: base64\r\n\r\n%s",
		ctype, name, name, strings.Join(lines, "\r\n"))
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../../testdata/statements/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseStatementMail(t *testing.T) {
	pdf := fixture(t, "bank_nov_locked.pdf")
	raw := buildMail(`"Synthetic Bank" <estatement@synthbank.example>`, "=?UTF-8?B?"+base64.StdEncoding.EncodeToString([]byte("Your e-Statement for November 2025 ₹"))+"?=",
		"Content-Type: multipart/alternative; boundary=\"alt\"\r\n\r\n--alt\r\n"+
			textPart("Dear Customer,\r\nYour statement is attached.\r\nThe PDF is password protected. The password is your\r\ndate of birth in DDMMYYYY format.\r\nRegards")+
			"\r\n--alt\r\n"+htmlPartQP("<p>Dear Customer,</p><p>Your statement is attached.</p>")+"\r\n--alt--",
		filePart("Statement_Nov2025.pdf", "application/octet-stream", pdf),
		"Content-Type: image/png\r\nContent-Disposition: inline; filename=\"logo.png\"\r\nContent-Transfer-Encoding: base64\r\n\r\niVBORw0KGgo=")
	m, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.From != "estatement@synthbank.example" || m.Subject != "Your e-Statement for November 2025 ₹" || m.MessageID == "" || m.Date == nil {
		t.Fatalf("headers: %+v", m)
	}
	if !strings.Contains(m.Text, "date of birth in DDMMYYYY") || strings.Contains(m.Text, "<p>") {
		t.Fatalf("text prefers text/plain: %q", m.Text)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "Statement_Nov2025.pdf" || !bytes.Equal(m.Attachments[0].Data, pdf) {
		t.Fatalf("attachments: %d", len(m.Attachments))
	}
	hint := PasswordHint(m.Subject + "\n" + m.Text)
	if !strings.Contains(hint, "date of birth in DDMMYYYY") || strings.Contains(hint, "Dear") {
		t.Fatalf("hint %q", hint)
	}
}

func TestParseHTMLAlertAndForward(t *testing.T) {
	alert := buildMail("alerts@synthbank.example", "Transaction alert",
		htmlPartQP(`<html><head><style>p{color:red}</style></head><body><table><tr><td>Rs.1,250.00</td><td>debited from a/c XX2210</td></tr></table>`+
			`<p>on 01-12-25 to VPA shop@upi.&nbsp;Avl Bal Rs 12,345.00</p></body></html>`))
	m, err := Parse(alert)
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != "Rs.1,250.00 debited from a/c XX2210\n\non 01-12-25 to VPA shop@upi. Avl Bal Rs 12,345.00" {
		t.Fatalf("html text %q", m.Text)
	}
	if len(m.Attachments) != 0 {
		t.Fatal("alert has no attachments")
	}

	// A message forwarded as an attachment (message/rfc822) carries its statement inside.
	inner := buildMail("cards@synthcard.example", "Card statement", textPart("Password: first four letters of your name in small and DDMM"),
		filePart("card.pdf", "application/pdf", fixture(t, "card_nov_locked.pdf")))
	fwd := buildMail("kairav@gmail.example", "Fwd: Card statement", textPart("see below"),
		"Content-Type: message/rfc822\r\n\r\n"+string(inner))
	m, err = Parse(fwd)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "card.pdf" || !strings.Contains(m.Text, "first four letters") {
		t.Fatalf("forwarded: %d %q", len(m.Attachments), m.Text)
	}

	// Latin-1 body and a header that is not a valid address.
	latin := []byte("From: not an address\r\nSubject: x\r\nContent-Type: text/plain; charset=iso-8859-1\r\n\r\nCaf\xe9 \xa3")
	m, err = Parse(latin)
	if err != nil || m.Text != "Café £" || m.From != "" {
		t.Fatalf("latin-1: %v %+v", err, m)
	}
	if _, err := Parse([]byte("garbage without headers")); err == nil {
		t.Fatal("garbage parsed")
	}
}

func TestSignature(t *testing.T) {
	// Same vector as email-worker/test: the Worker and the backend must agree.
	sum := "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	got := Sign([]byte("test-secret"), "1764720000", "a@b.c", "kairav@mail.example.in", sum)
	if got != "1ebd942a3588c8be33adb3737d5ad9cb42f21dd5487488c6340c84ab667fc8c2" {
		t.Fatalf("signature %s", got)
	}
	now := time.Unix(1764720000, 0)
	ok := func(secret, ts, to, body, sig string, at time.Time) bool {
		return Verify([]byte(secret), ts, "a@b.c", to, []byte(body), sig, at) == nil
	}
	if !ok("test-secret", "1764720000", "kairav@mail.example.in", "hello", got, now.Add(4*time.Minute)) {
		t.Fatal("valid request refused")
	}
	for name, bad := range map[string]bool{
		"stale":        ok("test-secret", "1764720000", "kairav@mail.example.in", "hello", got, now.Add(6*time.Minute)),
		"wrong body":   ok("test-secret", "1764720000", "kairav@mail.example.in", "hellO", got, now),
		"wrong to":     ok("test-secret", "1764720000", "dad@mail.example.in", "hello", got, now),
		"no secret":    ok("", "1764720000", "kairav@mail.example.in", "hello", got, now),
		"bad ts":       ok("test-secret", "soon", "kairav@mail.example.in", "hello", got, now),
		"wrong secret": ok("other", "1764720000", "kairav@mail.example.in", "hello", got, now),
	} {
		if bad {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestPasswordHint(t *testing.T) {
	for in, want := range map[string]string{
		"Hi\nTo open, use password: PAN in capitals.\nThanks":                      "To open, use password: PAN in capitals.",
		"This document is password protected; enter your\nDOB (DDMMYY) and last 5": "This document is password protected; enter your DOB (DDMMYY) and last 5",
		"No hint here": "No hint here",
	} {
		if got := PasswordHint(in); got != want {
			t.Errorf("PasswordHint(%q) = %q", in, got)
		}
	}
}
