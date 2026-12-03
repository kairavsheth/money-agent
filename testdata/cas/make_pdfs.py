"""Builds the synthetic CAMS/KFintech-style detailed CAS PDFs in this folder.
Dev-only: needs `pip install pypdf cryptography`. Run from the repo root:

    python testdata/cas/make_pdfs.py

Everything here is made up: names, PANs, folio numbers, ISINs, NAVs. Figures are computed (running
unit balance, cost, market value) so the good files are internally consistent; the third file is
deliberately tampered with so Check has something to find. Text cells are placed at x positions in
Helvetica, like the real statements, so the tests exercise pdftotext -layout on column geometry.
"""
import io
import os
import sys
from decimal import Decimal as D, ROUND_HALF_UP

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "statements"))
from make_pdfs import pdf, encrypt  # noqa: E402  (reuse the statements generator's PDF writer)

HERE = os.path.dirname(os.path.abspath(__file__))


def q(x, places):
    return x.quantize(D(1).scaleb(-places), rounding=ROUND_HALF_UP)


def indian(x, places):
    s = f"{abs(x):.{places}f}"
    whole, _, frac = s.partition(".")
    if len(whole) > 3:
        head, tail = whole[:-3], whole[-3:]
        parts = []
        while len(head) > 2:
            parts.insert(0, head[-2:])
            head = head[:-2]
        if head:
            parts.insert(0, head)
        whole = ",".join(parts + [tail])
    return whole + ("." + frac if frac else "")


def num(x, places):
    s = indian(x, places)
    return f"({s})" if x < 0 else s


def dstr(d):
    return d.strftime("%d-%b-%Y")


import datetime as dt


def date(s):
    return dt.datetime.strptime(s, "%Y-%m-%d").date()


class Scheme:
    def __init__(self, code, name, isin, advisor, rta, opening, cost, wrap_at=None):
        self.code, self.name, self.isin, self.advisor, self.rta = code, name, isin, advisor, rta
        self.wrap_at = wrap_at  # split the printed scheme line after this many chars of name
        self.bal = D(opening)
        self.cost = D(cost)
        self.opening = self.bal
        self.txns = []  # ("txn", date, [desc lines], amount|None, units|None, nav|None, bal|None) / ("tax", date, text, amount)
        self.closing = None

    def start_period(self):
        self.opening = self.bal
        self.txns = []

    def buy(self, d, desc, amount, nav, stamp=True):
        amount, nav = D(amount), D(nav)
        sd = max(q(amount * D("0.00005"), 2), D("0.01")) if stamp else D(0)
        units = q((amount - sd) / nav, 3)
        self.bal += units
        self.cost += amount
        self.txns.append(["txn", date(d), desc if isinstance(desc, list) else [desc], amount, units, nav, self.bal])
        if stamp:
            self.txns.append(["tax", date(d), "*** Stamp Duty ***", sd])

    def sell(self, d, desc, units, nav, stt=True):
        units, nav = D(units), D(nav)
        amount = q(units * nav, 2)
        self.cost -= q(self.cost * units / self.bal, 2)
        self.bal -= units
        self.txns.append(["txn", date(d), desc if isinstance(desc, list) else [desc], -amount, -units, nav, self.bal])
        if stt:
            self.txns.append(["tax", date(d), "*** STT Paid ***", max(q(amount * D("0.00001"), 2), D("0.01"))])
        return amount

    def switch_in(self, d, desc, amount, nav):
        amount, nav = D(amount), D(nav)
        units = q(amount / nav, 3)
        self.bal += units
        self.cost += amount
        self.txns.append(["txn", date(d), [desc], amount, units, nav, self.bal])

    def dividend_reinvest(self, d, desc, amount, nav):
        amount, nav = D(amount), D(nav)
        units = q(amount / nav, 3)
        self.bal += units
        self.cost += amount
        self.txns.append(["txn", date(d), [desc], amount, units, nav, self.bal])

    def close(self, nav_date, nav):
        nav = D(nav)
        self.closing = (nav_date, nav, q(self.cost, 2), q(self.bal * nav, 2))


def build_portfolio():
    """Returns [(amc, [(folio, [Scheme])])] with state that carries across the two periods."""
    s1 = Scheme("SYN101", "Synthetic Bluechip Equity Fund - Direct Growth", "INF000A01AB1", "DIRECT", "CAMS", "250.000", "10000.00")
    s2 = Scheme("SYN102", "Synthetic Long Duration Government Securities Fund of Fund - Direct Plan - Growth Option",
                "INF000A01CD7", "DIRECT", "CAMS", "0.000", "0.00", wrap_at=60)
    s3 = Scheme("SYN103", "Synthetic Small Cap Fund - Regular Plan - Growth", "INF000A01EF4", "ARN-123456", "CAMS", "75.250", "6000.00")
    s4 = Scheme("FIC201", "Fictional Flexi Cap Fund - Direct - Growth", "INF111B01GH9", "DIRECT", "KFINTECH", "100.000", "4000.00")
    s5 = Scheme("IMG301", "Imaginary Dynamic Bond Fund - Direct - Reinvestment of Income Distribution cum Capital Withdrawal",
                "INF222C01JK2", "DIRECT", "CAMS", "500.000", "25000.00", wrap_at=60)
    return [
        ("Synthetic Mutual Fund", [("10000001 / 11", "ABCDE1234F", [s1, s2]), ("10000002", "ABCDE1234F", [s3])]),
        ("Fictional Asset Management Mutual Fund", [("20000007 / 0", "ABCDE1234F", [s4])]),
        ("Imaginary MF", [("30000001", "ABCDE1234F", [s5])]),
    ], (s1, s2, s3, s4, s5)


def period1(s):
    s1, s2, s3, s4, s5 = s
    for x in s:
        x.start_period()
    s1.buy("2025-04-10", "Purchase - Systematic Investment Instalment No - 1/120", "5000.00", "52.3400")
    s1.buy("2025-05-10", "Purchase - Systematic Investment Instalment No - 2/120", "5000.00", "53.1200")
    s1.buy("2025-06-10", "Purchase - Systematic Investment Instalment No - 3/120", "5000.00", "51.9000")
    out = s1.sell("2025-07-15", "Redemption", "40.000", "55.2100")
    s1.sell("2025-08-04", "Switch Out - To Synthetic Long Duration FoF", "20.000", "56.0000", stt=False)
    s1.buy("2025-09-10", "Purchase - Systematic Investment Instalment No - 6/120", "5000.00", "57.0100")
    s2.switch_in("2025-08-04", "Switch In - From Synthetic Bluechip Equity Fund", "1120.00", "18.4000")
    s2.buy("2025-09-01", "Additional Purchase", "10000.00", "18.9000")
    # s3: no transactions in this period (zero-transaction scheme)
    s4.buy("2025-04-21", "Purchase", "20000.00", "41.5000")
    s4.buy("2025-05-21", ["Systematic Investment Purchase - Instalment No - 2/60", "(Registered via NACH Mandate UMRN SYN000000001)"], "3000.00", "42.2500")
    s4.buy("2025-06-23", "Systematic Investment Purchase - Instalment No - 3/60", "3000.00", "43.1000")
    s4.buy("2025-07-21", "Systematic Investment Purchase - Instalment No - 4/60", "3000.00", "44.8000")
    s4.sell("2025-08-18", "Redemption - Partial", "150.000", "45.2000")
    s4.buy("2025-09-22", "Systematic Investment Purchase - Instalment No - 6/60", "3000.00", "46.3500")
    s5.dividend_reinvest("2025-06-30", "Dividend Reinvestment @ Rs.0.4500 per unit", "225.00", "49.8000")
    s5.buy("2025-08-12", "Purchase", "10000.00", "50.1000")
    for x, nd, nav in ((s1, "2025-09-30", "57.4400"), (s2, "2025-09-30", "19.0200"), (s3, "2025-09-30", "81.7000"),
                       (s4, "2025-09-30", "46.8800"), (s5, "2025-09-30", "50.6200")):
        x.close(date(nd), nav)


def period2(s):
    s1, s2, s3, s4, s5 = s
    for x in s:
        x.start_period()
    s1.buy("2025-10-10", "Purchase - Systematic Investment Instalment No - 7/120", "5000.00", "58.1000")
    s1.buy("2025-11-10", "Purchase - Systematic Investment Instalment No - 8/120", "5000.00", "58.9500")
    s1.buy("2025-12-10", "Purchase - Systematic Investment Instalment No - 9/120", "5000.00", "60.2000")
    s1.sell("2026-02-16", "Redemption", "25.500", "61.8800")
    s2.buy("2025-10-15", "Additional Purchase", "2500.00", "19.2500")
    s3.buy("2025-11-03", "Purchase", "15000.00", "84.3000")
    s3.sell("2026-03-02", ["Redemption - Units redeemed against exit load waiver", "as per SID clause 4.2"], "30.000", "88.0000")
    s4.buy("2025-10-21", "Systematic Investment Purchase - Instalment No - 7/60", "3000.00", "47.5000")
    s4.buy("2025-11-21", "Systematic Investment Purchase - Instalment No - 8/60", "3000.00", "47.1000")
    s4.buy("2025-12-22", "Systematic Investment Purchase - Instalment No - 9/60", "3000.00", "48.9000")
    s4.buy("2026-01-21", "Systematic Investment Purchase - Instalment No - 10/60", "3000.00", "49.7500")
    s4.buy("2026-02-23", "Systematic Investment Purchase - Instalment No - 11/60", "3000.00", "48.2000")
    s5.dividend_reinvest("2025-12-31", "Dividend Reinvestment @ Rs.0.4800 per unit", "275.00", "50.9000")
    for x, nav in ((s1, "62.4000"), (s2, "19.6000"), (s3, "86.1000"), (s4, "50.0500"), (s5, "51.4000")):
        x.close(date("2026-03-31"), nav)


# ---------------------------------------------------------------- layout

X_DATE, X_DESC, X_AMT, X_UNITS, X_NAV, X_BAL = 40, 105, 330, 388, 440, 492


def lay(portfolio, p_from, p_to):
    """Flatten the portfolio into page-layout rows; ("break",) forces a page break."""
    rows = []

    def text(t, size=8, extra=()):
        rows.append(("cells", [(40, t, size)] + list(extra)))

    text("Email Id: test.investor@example.com")
    text("TEST INVESTOR ONE", 9)
    text("12 Imaginary Lane, Sample Nagar")
    text("Mumbai 400001")
    text("")
    text("PORTFOLIO SUMMARY", 9)
    for amc, folios in portfolio:
        text(amc, 8, [(330, "see detail below", 8)])
    text("")
    text("Mutual Fund Detailed Statement", 9)
    text("")
    for amc, folios in portfolio:
        text(amc, 9)
        for folio, pan, schemes in folios:
            rows.append(("cells", [(40, f"Folio No: {folio}", 8), (200, f"PAN: {pan}", 8), (330, "KYC: OK", 8), (400, "PAN: OK", 8)]))
            text("TEST INVESTOR ONE", 8)
            text("")
            for s in schemes:
                head = f"{s.code}-{s.name}"
                tail = f"- ISIN: {s.isin}(Advisor: {s.advisor}) Registrar : {s.rta}"
                if s.wrap_at:
                    cut = head.rfind(" ", 0, s.wrap_at + len(s.code) + 1)
                    text(head[:cut])
                    text(head[cut + 1:] + " " + tail)
                else:
                    text(head + " " + tail)
                text(f"Opening Unit Balance: {indian(s.opening, 3)}")
                for t in s.txns:
                    if t[0] == "tax":
                        rows.append(("cells", [(X_DATE, dstr(t[1]), 8), (X_DESC, t[2], 8), (X_AMT, indian(t[3], 2), 8)]))
                        continue
                    _, d, desc, amount, units, nav, bal = t
                    rows.append(("cells", [(X_DATE, dstr(d), 8), (X_DESC, desc[0], 8), (X_AMT, num(amount, 2), 8),
                                           (X_UNITS, num(units, 3), 8), (X_NAV, indian(nav, 4), 8), (X_BAL, indian(bal, 3), 8)]))
                    for extra in desc[1:]:
                        rows.append(("cells", [(X_DESC, extra, 8)]))
                    if t[-1] == "BREAK":  # never; kept simple, breaks are inserted by page_break_after
                        pass
                nd, nav, cost, mv = s.closing
                rows.append(("cells", [(40, f"Closing Unit Balance: {indian(s.bal, 3)}", 8), (200, f"NAV on {dstr(nd)}: INR {indian(nav, 4)}", 8),
                                       (360, f"Total Cost Value: {indian(cost, 2)}", 8)]))
                rows.append(("cells", [(40, f"Market Value on {dstr(nd)}: INR {indian(mv, 2)}", 8)]))
                text("")
    return rows


def paginate(rows, p_from, p_to, break_after_texts=()):
    """Cut rows into pages of ~52 lines; a page also breaks right after any row containing a given
    text (to force a break in the middle of a scheme's transaction list)."""
    pages, cur = [[]], 0
    for r in rows:
        pages[-1].append(r)
        txt = " ".join(c[1] for c in r[1])
        if len(pages[-1]) >= 52 or any(b in txt for b in break_after_texts):
            pages.append([])
    if not pages[-1]:
        pages.pop()
    out = []
    n = len(pages)
    for i, rows_ in enumerate(pages, 1):
        cells = [(40, 812, 11, "Consolidated Account Statement"),
                 (40, 798, 8, f"{dstr(p_from)} To {dstr(p_to)}"),
                 (400, 812, 8, "Synthetic Registrar Services"),
                 (40, 776, 7, "Date"), (X_DESC, 776, 7, "Transaction"), (X_AMT, 776, 7, "Amount"), (X_UNITS, 776, 7, "Units"),
                 (X_NAV, 776, 7, "Price"), (X_BAL, 776, 7, "Unit"),
                 (X_AMT, 767, 7, "(INR)"), (X_BAL, 767, 7, "Balance")]
        y = 748
        for _, cs in rows_:
            for x, t, size in cs:
                if t:
                    cells.append((x, y, size, t))
            y -= 12.5
        cells.append((250, 28, 7, f"Page {i} of {n}"))
        out.append(cells)
    return out


def make(period_fn, p_from, p_to, break_after=()):
    portfolio, s = build_portfolio()
    return portfolio, s


def build(name, passwords, periods, tamper=None, break_after=()):
    portfolio, s = build_portfolio()
    for fn, _, _ in periods[:-1]:
        fn(s)
    fn, p_from, p_to = periods[-1]
    fn(s)
    if tamper:
        tamper(s)
    rows = lay(portfolio, p_from, p_to)
    data = pdf(paginate(rows, p_from, p_to, break_after))
    pw, algo = passwords
    open(os.path.join(HERE, name), "wb").write(encrypt(data, pw, algo))


P1 = (period1, date("2025-04-01"), date("2025-09-30"))
P2 = (period2, date("2025-10-01"), date("2026-03-31"))


def tamper(s):
    s1, s2, s3, s4, s5 = s
    s1.bal += D("10.000")  # closing units that do not follow from the lines
    s4.txns[2][6] += D("1.000")  # one printed running balance that does not follow


if __name__ == "__main__":
    # Page breaks land in the middle of Fictional Flexi Cap's transaction list (after the 2nd SIP line).
    brk = ("Instalment No - 3/60",)
    build("cas_2025h1.pdf", ("ABCDE1234F", "AES-256"), [P1], break_after=brk)
    build("cas_2025h2.pdf", ("ABCDE1234F", "AES-256"), [P1, P2], break_after=("Instalment No - 9/60",))
    build("cas_inconsistent.pdf", ("01011990", "AES-128"), [P1], tamper=tamper, break_after=brk)
