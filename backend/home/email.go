package home

// emailAction opens a drafted email in the phone's mail app. from, when known, is the address the
// merchant or bank already writes to: the member picks it as the sender there.
func emailAction(label, to, from, subject, body string) Action {
	a := Action{Label: label, Primary: true, Type: Email, To: to, Subject: subject, Text: body, Done: "Opened in your mail app"}
	if from != "" {
		a.Note = "Send it from " + from
		a.Done = "Opened. Send it from " + from
	}
	return a
}
