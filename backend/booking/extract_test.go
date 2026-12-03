package booking

import (
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/ingest"
)

// Fixtures are synthetic: invented providers, references and amounts, in the shapes confirmation and
// cancellation emails commonly take. Each is redacted the way email intake stores it before it is
// read, so the extractor sees exactly what the database holds.
type fixture struct {
	name, from, text string
	want             Extracted
	start, end       string // YYYY-MM-DD or ""
	refundBy         string
}

func day(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, _ := time.Parse("2006-01-02", s)
	return &t
}

func paise(p int64) *int64 { return &p }

var confirmations = []fixture{
	{name: "flight direct, round trip", from: `"Skyline Air" <noreply@skylineair.example>`,
		text: `Your booking is confirmed - PNR K7QX2M

Dear Traveller,
Thank you for flying with Skyline Air.
PNR: K7QX2M
Flight: SK 512
From: Pune (PNQ)
To: Goa (GOI)
Departure: Sat, 12 Dec 2026, 06:15
Arrival: Sat, 12 Dec 2026, 07:30
Return: Thu, 17 Dec 2026, 19:40
Total fare: ₹9,840.00
Cancellation policy: ₹3,000 per passenger up to 2 hours before departure.
Web check-in opens 48 hours before departure.`,
		want:  Extracted{Kind: Flight, Provider: "Skyline Air", PNR: "K7QX2M", Origin: "Pune", Destination: "Goa", AmountPaise: paise(984000), Terms: "₹3,000 per passenger up to 2 hours before departure."},
		start: "2026-12-12", end: "2026-12-17"},
	{name: "flight via aggregator, table cells", from: `TripNest Bookings <trips@tripnest.example>`,
		text: `E-ticket for your flight

Booking ID: TN-88231 | Airline PNR: 5RT9WQ
Sector: Bengaluru - Kochi
Date of Journey: 03-Jan-2027
Passenger: A. Traveller | Cabin: Economy
Amount Paid: INR 6,215
Baggage: 15 kg check-in, 7 kg cabin`,
		want:  Extracted{Kind: Flight, Provider: "TripNest Bookings", PNR: "5RT9WQ", Origin: "Bengaluru", Destination: "Kochi", AmountPaise: paise(621500)},
		start: "2027-01-03"},
	{name: "flight, month-first dates, no display name", from: `bookings@cloudhop.example`,
		text: `Itinerary - Booking reference ZX4P9L

Your flight itinerary
Booking reference: ZX4P9L
Onward: Delhi to Jaipur on Jan 22, 2027
Return journey: Jan 25, 2027
Grand total: Rs. 7,410.50
Non-refundable fare. Cancellation charges apply as per fare rules.`,
		want:  Extracted{Kind: Flight, Provider: "cloudhop", PNR: "ZX4P9L", Origin: "Delhi", Destination: "Jaipur", AmountPaise: paise(741050), Terms: "Non-refundable fare. Cancellation charges apply as per fare rules."},
		start: "2027-01-22", end: "2027-01-25"},

	{name: "train, numeric PNR redacted", from: `"IronTrail Tickets" <tickets@irontrail.example>`,
		text: `Train ticket booked: PNR 4521879630

PNR No: 4521879630
Train: 12051 / Konkan Coast Express
From: Mumbai CSMT
To: Madgaon
Date of Journey: 12/12/2026
Class: 3A | Coach: B2 | Berth: 34
Total Fare: Rs 1,845.00
Cancellation: Charges as per railway rules; no refund after chart preparation.`,
		want:  Extracted{Kind: Train, Provider: "IronTrail Tickets", PNR: "XX9630", Origin: "Mumbai CSMT", Destination: "Madgaon", AmountPaise: paise(184500), Terms: "Charges as per railway rules; no refund after chart preparation."},
		start: "2026-12-12"},
	{name: "train, arrow route", from: `Ticketrail Co <hello@ticketrail.example>`,
		text: `Booking confirmed

Your train booking is confirmed.
PNR Number: XXXXXX3650
Journey: Chennai Egmore → Madurai
Departure: 05 January 2027, 21:40
Coach: S4, Berth 12
Amount: ₹ 640.00`,
		want:  Extracted{Kind: Train, Provider: "Ticketrail Co", PNR: "XX3650", Origin: "Chennai Egmore", Destination: "Madurai", AmountPaise: paise(64000)},
		start: "2027-01-05"},
	{name: "train, booking id and boarding station", from: `"Platform Nine" <hello@platformnine.example>`,
		text: `Your e-ticket

Booking ID: TR77120
Boarding at: Ahmedabad
Destination: Udaipur City
Travel date: Feb 06, 2027
Train: Lakeview Express, Coach A1
Total paid: INR 1,120`,
		want:  Extracted{Kind: Train, Provider: "Platform Nine", PNR: "TR77120", Origin: "Ahmedabad", Destination: "Udaipur City", AmountPaise: paise(112000)},
		start: "2027-02-06"},

	{name: "bus, boarding and dropping points", from: `"RoadOwl Travels" <tickets@roadowl.example>`,
		text: `Your bus ticket - Ticket No RO5521

Ticket No: RO5521
Bus operator: RoadOwl Travels (Sleeper)
Boarding point: Pune, Swargate
Dropping point: Panaji, Kadamba stand
Date of journey: 11 Dec 2026
Departure time: 21:30
Seat no: L4, L5
Total amount: ₹2,400.00
Cancellation policy: 50% refund up to 12 hours before departure.`,
		want:  Extracted{Kind: Bus, Provider: "RoadOwl Travels", PNR: "RO5521", Origin: "Pune", Destination: "Panaji", AmountPaise: paise(240000), Terms: "50% refund up to 12 hours before departure."},
		start: "2026-12-11"},
	{name: "bus, route line", from: `Busboard <no-reply@busboard.example>`,
		text: `Booking confirmed: Hyderabad to Bengaluru

Booking ref: BB-310077
Route: Hyderabad to Bengaluru
Travel date: Fri, 15 Jan 2027
Operator: Nightjar Coaches
Seat no: 21 | Bus type: AC Sleeper
Fare: Rs.1,350`,
		want:  Extracted{Kind: Bus, Provider: "Busboard", PNR: "BB-310077", Origin: "Hyderabad", Destination: "Bengaluru", AmountPaise: paise(135000)},
		start: "2027-01-15"},
	{name: "bus, slash date", from: `"Nightjar Coaches" <care@nightjar.example>`,
		text: `e-Ticket

Reservation ID: NJ90412
From: Bengaluru
To: Mysuru
Journey date: 20/02/2027
Bus: Nightjar Volvo, seat 7
Total: ₹ 499`,
		want:  Extracted{Kind: Bus, Provider: "Nightjar Coaches", PNR: "NJ90412", Origin: "Bengaluru", Destination: "Mysuru", AmountPaise: paise(49900)},
		start: "2027-02-20"},

	{name: "hotel via aggregator", from: `StayLoop <stays@stayloop.example>`,
		text: `Booking confirmed at Sea Breeze Residency

Booking ID: SL4410982
Hotel: Sea Breeze Residency
City: Panaji
Check-in: Sat, 12 Dec 2026 (2 PM)
Check-out: Thu, 17 Dec 2026 (11 AM)
Room: Deluxe, 1 room, 5 nights
Total amount: ₹18,500.00
Free cancellation until 10 Dec 2026. After that, the first night is charged.`,
		want:  Extracted{Kind: Hotel, Provider: "StayLoop", PNR: "SL4410982", Destination: "Panaji", AmountPaise: paise(1850000), Terms: "Free cancellation until 10 Dec 2026. After that, the first night is charged."},
		start: "2026-12-12", end: "2026-12-17"},
	{name: "hotel direct, arrival and departure", from: `"Hillcrest Inn" <frontdesk@hillcrestinn.example>`,
		text: `Reservation confirmation

Confirmation number: HCI-2207
Arrival date: 23 Jan 2027
Departure date: 26 Jan 2027
Location: Munnar
Room type: Garden view | Guests: 2 adults
Total price: INR 12,600
Cancellation policy: Non-refundable`,
		want:  Extracted{Kind: Hotel, Provider: "Hillcrest Inn", PNR: "HCI-2207", Destination: "Munnar", AmountPaise: paise(1260000), Terms: "Non-refundable"},
		start: "2027-01-23", end: "2027-01-26"},
	{name: "hotel, city from address", from: `"RoomBay Hotels" <bookings@roombay.example>`,
		text: `Your stay is booked

Reservation number: RB-55019
Property: Lakeside Retreat
Check in date: Feb 06, 2027
Check out date: Feb 08, 2027
Nights: 2
Grand total: Rs 7,980
Address: 14 Lake Road, Udaipur`,
		want:  Extracted{Kind: Hotel, Provider: "RoomBay Hotels", PNR: "RB-55019", Destination: "Udaipur", AmountPaise: paise(798000)},
		start: "2027-02-06", end: "2027-02-08"},
}

var cancellations = []fixture{
	{name: "flight cancelled, refund in working days", from: `"Skyline Air" <noreply@skylineair.example>`,
		text: `Your booking K7QX2M has been cancelled

PNR: K7QX2M
Your booking has been cancelled as requested.
Refund amount: ₹6,840.00
The refund will be credited to your original payment method within 7 working days.`,
		want: Extracted{Cancellation: true, Provider: "Skyline Air", PNR: "K7QX2M", RefundPaise: paise(684000), RefundWithinDays: 11}},
	{name: "hotel cancelled, refund by a date", from: `StayLoop <stays@stayloop.example>`,
		text: `Cancellation confirmed - Booking ID SL4410982

Booking ID: SL4410982
Your cancellation is confirmed. A refund of Rs 18,500.00 has been initiated to your card.
Expected by: 20 Dec 2026`,
		want:     Extracted{Cancellation: true, Provider: "StayLoop", PNR: "SL4410982", RefundPaise: paise(1850000)},
		refundBy: "2026-12-20"},
	{name: "bus cancelled, no refund stated", from: `"RoadOwl Travels" <tickets@roadowl.example>`,
		text: `Ticket cancelled

Ticket No: RO5521
Your ticket cancelled successfully. Any refund due as per the policy will be processed.`,
		want: Extracted{Cancellation: true, Provider: "RoadOwl Travels", PNR: "RO5521"}},
	{name: "train cancelled, refund range", from: `"IronTrail Tickets" <tickets@irontrail.example>`,
		text: `PNR 4521879630 cancelled

PNR No: 4521879630
Train: 12051 / Konkan Coast Express
Refundable amount: ₹1,605.00
Refunds reach the source account within 5-7 days.`,
		want: Extracted{Kind: Train, Cancellation: true, Provider: "IronTrail Tickets", PNR: "XX9630", RefundPaise: paise(160500), RefundWithinDays: 7}},
}

func eqDay(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func eqP(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func check(t *testing.T, f fixture) {
	t.Helper()
	got := Extract(f.from, ingest.Redact(f.text))
	if got == nil {
		t.Fatalf("%s: nothing extracted", f.name)
	}
	w := f.want
	if got.Kind != w.Kind || got.Cancellation != w.Cancellation || got.Provider != w.Provider || got.PNR != w.PNR ||
		got.Origin != w.Origin || got.Destination != w.Destination || got.Terms != w.Terms ||
		got.RefundWithinDays != w.RefundWithinDays {
		t.Errorf("%s:\n got %+v\nwant %+v", f.name, *got, w)
	}
	if !eqP(got.AmountPaise, w.AmountPaise) || !eqP(got.RefundPaise, w.RefundPaise) {
		t.Errorf("%s: amount %v refund %v, want %v %v", f.name, got.AmountPaise, got.RefundPaise, w.AmountPaise, w.RefundPaise)
	}
	if !eqDay(got.StartsOn, day(f.start)) || !eqDay(got.EndsOn, day(f.end)) || !eqDay(got.RefundBy, day(f.refundBy)) {
		t.Errorf("%s: dates %v..%v refund by %v, want %s..%s %s", f.name, got.StartsOn, got.EndsOn, got.RefundBy, f.start, f.end, f.refundBy)
	}
}

func TestConfirmations(t *testing.T) {
	per := map[string]int{}
	for _, f := range confirmations {
		check(t, f)
		per[f.want.Kind]++
	}
	for _, k := range []string{Flight, Train, Bus, Hotel} {
		if per[k] < 3 {
			t.Errorf("only %d %s fixtures", per[k], k)
		}
	}
}

func TestCancellations(t *testing.T) {
	for _, f := range cancellations {
		check(t, f)
	}
}

func TestNotBookings(t *testing.T) {
	for _, text := range []string{
		"Rs.450.00 debited from a/c XX2210 on 02 Dec 2026 to VPA shop@ybl. UPI ref 403011111111.",
		"Your OTP for booking is 482913. Do not share it with anyone.",
		"Fly to Goa from ₹2,999! Book flights now, offer ends 12 Dec 2026.",
		"Your card statement for Nov 2026 is ready. Total amount due: Rs 12,400.00. Due date: 20 Dec 2026.",
	} {
		if got := Extract("alerts@bank.example", ingest.Redact(text)); got != nil {
			t.Errorf("%q read as a booking: %+v", text, *got)
		}
	}
	// A confirmation's cancellation policy is not a cancellation.
	if IsCancellation(confirmations[0].text) || IsCancellation(confirmations[9].text) {
		t.Error("policy read as a cancellation")
	}
}

func TestFindDate(t *testing.T) {
	for in, want := range map[string]string{
		"Sat, 12 Dec 2026, 06:15": "2026-12-12", "03-Jan-27": "2027-01-03", "Jan 22, 2027": "2027-01-22",
		"12/12/2026": "2026-12-12", "2026-12-03": "2026-12-03", "5th March 2027": "2027-03-05",
	} {
		if got := FindDate(in); got == nil || got.Format("2006-01-02") != want {
			t.Errorf("FindDate(%q) = %v, want %s", in, got, want)
		}
	}
	for _, in := range []string{"Dec 12", "31 Feb 2027", "12 hours"} {
		if got := FindDate(in); got != nil {
			t.Errorf("FindDate(%q) = %v", in, got)
		}
	}
}
