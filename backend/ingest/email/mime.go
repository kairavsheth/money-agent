package email

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
)

// Message is what intake needs from a raw RFC 5322 message.
type Message struct {
	From        string // address only, lower case
	Subject     string
	MessageID   string // without angle brackets
	Date        *time.Time
	Text        string // the text/plain body, else the HTML body as text
	Attachments []Attachment
}

type Attachment struct {
	Name        string
	ContentType string
	Data        []byte
}

const maxDepth = 8

var wordDecoder = &mime.WordDecoder{CharsetReader: charsetReader}

// Parse reads a raw message. Nested multiparts and forwarded messages (message/rfc822) are walked;
// a forwarded message's attachments count as this message's.
func Parse(raw []byte) (*Message, error) {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotEmail, err)
	}
	out := &Message{}
	if a, err := mail.ParseAddress(decodeHeader(m.Header.Get("From"))); err == nil {
		out.From = strings.ToLower(a.Address)
	}
	out.Subject = decodeHeader(m.Header.Get("Subject"))
	out.MessageID = strings.Trim(strings.TrimSpace(m.Header.Get("Message-Id")), "<>")
	if d, err := m.Header.Date(); err == nil {
		out.Date = &d
	}
	var plain, htmlText []string
	walk(textproto(m.Header), m.Body, 0, out, &plain, &htmlText)
	if len(plain) > 0 {
		out.Text = strings.Join(plain, "\n\n")
	} else {
		out.Text = strings.Join(htmlText, "\n\n")
	}
	out.Text = strings.TrimSpace(out.Text)
	return out, nil
}

type header interface{ Get(string) string }

func textproto(h mail.Header) header { return h }

func decodeHeader(s string) string {
	if d, err := wordDecoder.DecodeHeader(s); err == nil {
		return strings.TrimSpace(d)
	}
	return strings.TrimSpace(s)
}

func walk(h header, body io.Reader, depth int, out *Message, plain, htmlText *[]string) {
	if depth > maxDepth {
		return
	}
	ctype, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		ctype, params = "text/plain", map[string]string{}
	}
	ctype = strings.ToLower(ctype)
	data, _ := io.ReadAll(decodeTransfer(h.Get("Content-Transfer-Encoding"), body))

	if strings.HasPrefix(ctype, "multipart/") {
		mr := multipart.NewReader(bytes.NewReader(data), params["boundary"])
		for {
			p, err := mr.NextRawPart() // raw: transfer encodings are decoded here, not by multipart
			if err != nil {
				return
			}
			walk(p.Header, p, depth+1, out, plain, htmlText)
		}
	}
	if ctype == "message/rfc822" {
		if inner, err := mail.ReadMessage(bytes.NewReader(data)); err == nil {
			walk(textproto(inner.Header), inner.Body, depth+1, out, plain, htmlText)
		}
		return
	}

	disp, dparams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	name := decodeHeader(dparams["filename"])
	if name == "" {
		name = decodeHeader(params["name"])
	}
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	if name == "." || name == "/" {
		name = ""
	}
	isText := ctype == "text/plain" || ctype == "text/html"
	if strings.EqualFold(disp, "attachment") || name != "" || !isText {
		if len(data) > 0 && !strings.HasPrefix(ctype, "image/") {
			out.Attachments = append(out.Attachments, Attachment{Name: name, ContentType: ctype, Data: data})
		}
		return
	}
	text := toUTF8(data, params["charset"])
	if ctype == "text/html" {
		*htmlText = append(*htmlText, HTMLText(text))
	} else {
		*plain = append(*plain, text)
	}
}

func decodeTransfer(enc string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &stripSpace{r: r})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// stripSpace drops line breaks and spaces inside base64 bodies.
type stripSpace struct{ r io.Reader }

func (s *stripSpace) Read(p []byte) (int, error) {
	for {
		n, err := s.r.Read(p)
		j := 0
		for _, c := range p[:n] {
			if c != '\r' && c != '\n' && c != ' ' && c != '\t' {
				p[j] = c
				j++
			}
		}
		if j > 0 || err != nil {
			return j, err
		}
	}
}

func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(charset)
	if err != nil {
		return nil, err
	}
	return enc.NewDecoder().Reader(input), nil
}

func toUTF8(b []byte, charset string) string {
	cs := strings.ToLower(strings.TrimSpace(charset))
	if cs == "" || cs == "utf-8" || cs == "us-ascii" {
		if utf8.Valid(b) {
			return string(b)
		}
		cs = "windows-1252"
	}
	if r, err := charsetReader(cs, bytes.NewReader(b)); err == nil {
		if out, err := io.ReadAll(r); err == nil {
			return string(out)
		}
	}
	return strings.ToValidUTF8(string(b), "")
}

var (
	reDrop  = regexp.MustCompile(`(?is)<(script|style|head)\b.*?</(script|style|head)\s*>`)
	reBreak = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/tr|/li|/h[1-6]|/table)\b[^>]*>`)
	reCell  = regexp.MustCompile(`(?i)<\s*/t[dh]\s*>`)
	reTag   = regexp.MustCompile(`(?s)<[^>]*>`)
	reSpace = regexp.MustCompile(`[ \t\x{00a0}]+`)
	reLines = regexp.MustCompile(`\n\s*\n+`)
)

// HTMLText turns an HTML mail body into readable text: one line per block, cells separated by spaces.
func HTMLText(s string) string {
	s = reDrop.ReplaceAllString(s, "")
	s = reBreak.ReplaceAllString(s, "\n")
	s = reCell.ReplaceAllString(s, " ")
	s = reTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = reSpace.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.TrimSpace(reLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}
