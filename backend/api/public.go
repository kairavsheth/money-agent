package api

import (
	"net/http"
)

// Public pages Google's OAuth consent screen links to (home page, privacy policy, terms). They are
// static and carry no household data, so they need no auth. Google only publishes an External app
// once its Branding page points at pages like these on a domain the project has verified.
func publicRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", page(homePage))
	mux.HandleFunc("GET /privacy", page(privacyPage))
	mux.HandleFunc("GET /terms", page(termsPage))
}

func page(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Write([]byte(pageHead + body + pageFoot))
	}
}

const pageHead = `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Money agent</title>
<style>body{font:16px/1.55 system-ui,sans-serif;max-width:42rem;margin:2.5rem auto;padding:0 1.25rem;color:#1d1d1f}
h1{font-size:1.6rem}h2{font-size:1.15rem;margin-top:1.8rem}nav a{margin-right:1rem}</style></head><body>
<nav><a href="/">Home</a><a href="/privacy">Privacy</a><a href="/terms">Terms</a></nav>
`

const pageFoot = `</body></html>
`

const homePage = `<h1>Money agent</h1>
<p>Money agent is a private household finance assistant. It keeps one family's books: it reads bank
and card alerts, statements and contract notes, tracks shared expenses, bills and deadlines, and asks
the family to confirm anything it is unsure about.</p>
<p>It is not a public service. Only members invited into a household can use it, from the household's
Android app.</p>
`

const privacyPage = `<h1>Privacy policy</h1>
<p>Money agent is run privately by one household for its own members. This page explains what it does
with the data it can see.</p>

<h2>Google account data</h2>
<p>When a member links a mailbox with Google, Money agent asks only for read-only Gmail access
(<code>gmail.readonly</code>). It uses that access to find money-related mail, such as bank and card
alerts, statements, bills and contract notes, and to read those messages and their attachments.
Other mail is skipped after a first look at its sender and subject, and is not stored.</p>
<p>Money agent never sends, deletes or changes mail. Its use of information received from Google APIs
adheres to the <a href="https://developers.google.com/terms/api-services-user-data-policy">Google API
Services User Data Policy</a>, including the Limited Use requirements. Gmail data is not used for
advertising, is not sold, and is not shared with anyone outside the household, except that parts of a
message may be sent to an AI model provider to read it, under that provider's no-training terms.</p>

<h2>What is stored and where</h2>
<p>Transactions, balances and the documents they came from are stored in the household's own
database and file storage. Mailbox sign-in tokens are stored encrypted. Only members of the household
can see the household's data, and each member sees only the accounts shared with them.</p>

<h2>Removing access</h2>
<p>A member can unlink a mailbox in the app at any time, or revoke access from their Google account at
<a href="https://myaccount.google.com/permissions">myaccount.google.com/permissions</a>. Unlinking
deletes the stored sign-in token. A member can ask the household's administrator to delete their data.</p>
`

const termsPage = `<h1>Terms of use</h1>
<p>Money agent is a private tool that one household runs for its own members. It is provided as is,
with no warranty. It is not financial, tax or legal advice: check anything important against your
bank, broker or adviser.</p>
<p>Only invited household members may use it. By linking a mailbox you confirm that it is yours, or that
you are allowed to link it, and you can unlink it at any time.</p>
`
