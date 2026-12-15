"""Builds the synthetic PDF statements in this folder. Dev-only: needs `pip install pypdf cryptography`.

Run from the repo root: python testdata/statements/make_pdfs.py
Cells are placed at x positions in a proportional font, the way bank PDFs are, so the tests exercise
pdftotext -layout on real column geometry. All names and numbers are made up.
"""
import io
from pypdf import PdfReader, PdfWriter

def pdf(pages):
    """pages: list of lists of (x, y, size, text)."""
    objs = []
    def add(b):
        objs.append(b)
        return len(objs)
    font = add(b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
    page_ids = []
    pages_id = len(pages) * 2 + 2  # placeholder, fixed below
    contents = []
    for cells in pages:
        s = []
        for x, y, size, text in cells:
            t = text.replace("\\", "\\\\").replace("(", "\\(").replace(")", "\\)")
            s.append(f"BT /F1 {size} Tf {x} {y} Td ({t}) Tj ET")
        data = "\n".join(s).encode("latin-1")
        contents.append(add(b"<< /Length %d >>\nstream\n" % len(data) + data + b"\nendstream"))
    pages_id = len(objs) + len(pages) + 1
    for c in contents:
        page_ids.append(add(b"<< /Type /Page /Parent %d 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>" % (pages_id, font, c)))
    kids = " ".join(f"{p} 0 R" for p in page_ids).encode()
    assert add(b"<< /Type /Pages /Kids [" + kids + b"] /Count %d >>" % len(page_ids)) == pages_id
    catalog = add(b"<< /Type /Catalog /Pages %d 0 R >>" % pages_id)
    out = io.BytesIO()
    out.write(b"%PDF-1.7\n")
    offsets = []
    for i, o in enumerate(objs, 1):
        offsets.append(out.tell())
        out.write(b"%d 0 obj\n" % i + o + b"\nendobj\n")
    xref = out.tell()
    out.write(b"xref\n0 %d\n0000000000 65535 f \n" % (len(objs) + 1))
    for off in offsets:
        out.write(b"%010d 00000 n \n" % off)
    out.write(b"trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n" % (len(objs) + 1, catalog, xref))
    return out.getvalue()

def encrypt(data, password, algorithm, owner=None):
    w = PdfWriter(clone_from=PdfReader(io.BytesIO(data)))
    w.encrypt(user_password=password, owner_password=owner or password + "-owner", algorithm=algorithm)
    out = io.BytesIO()
    w.write(out)
    return out.getvalue()

def bank_pages():
    cols = [40, 100, 300, 380, 460, 530]  # date, narration, ref, withdrawal, deposit, balance (right-ish)
    head = [(40, 800, 14, "SYNTHETIC BANK LTD"),
            (40, 780, 9, "Account Number : XXXXXXXX2210        Branch : Fort, Mumbai"),
            (40, 766, 9, "Statement Period : 01/11/2026 to 30/11/2026"),
            (40, 740, 8, "Date"), (100, 740, 8, "Narration"), (300, 740, 8, "Chq./Ref.No."),
            (380, 740, 8, "Withdrawal Amt."), (460, 740, 8, "Deposit Amt."), (530, 740, 8, "Closing Balance")]
    rows = [
        ("01/11/2026", "OPENING BALANCE B/F", "", "", "", ""),
        ("02/11/2026", "NEFT CR-ACME CORP-SALARY NOV", "N306260012345", "", "85,000.00", "1,35,000.00"),
        ("03/11/2026", "UPI/403011111111/Zepto/zepto@ybl", "403011111111", "450.50", "", "1,34,549.50"),
        ("05/11/2026", "ATM WDL MUMBAI FORT", "000000000000", "2,000.00", "", "1,32,549.50"),
        ("09/11/2026", "UPI/403099999999/BESCOM/bescom@axis", "403099999999", "1,849.00", "", "1,30,700.50"),
    ]
    rows2 = [
        ("18/11/2026", "ACH D-SYNTHETIC MF-SIP", "ACH77001", "5,000.00", "", "1,25,700.50"),
        ("25/11/2026", "INT CREDIT", "", "", "312.00", "1,26,012.50"),
    ]
    def body(rs, top):
        cells = []
        y = top
        for r in rs:
            if r[1] == "OPENING BALANCE B/F":
                continue
            for x, v in zip(cols, r):
                if v:
                    cells.append((x, y, 8, v))
            y -= 14
        return cells, y
    p1, _ = body(rows, 722)
    p2, y = body(rows2, 722)
    summary = [(40, y - 30, 8, "STATEMENT SUMMARY"),
               (40, y - 46, 8, "Opening Balance"), (160, y - 46, 8, "Debits"), (260, y - 46, 8, "Credits"), (360, y - 46, 8, "Closing Bal"),
               (40, y - 60, 8, "50,000.00"), (160, y - 60, 8, "9,299.50"), (260, y - 60, 8, "85,312.00"), (360, y - 60, 8, "1,26,012.50")]
    foot = [(250, 40, 7, "Page %d of 2")]
    return [head + p1 + [(250, 40, 7, "Page 1 of 2")], head + p2 + summary + [(250, 40, 7, "Page 2 of 2")]]

def card_pages():
    cells = [(40, 800, 14, "SYNTHETIC CARD SERVICES"),
             (40, 780, 9, "Card Number : 4111 XXXX XXXX 4417"),
             (40, 766, 9, "Statement Date : 22/11/2026     Payment Due Date : 12/12/2026"),
             (40, 740, 8, "Opening Balance"), (160, 740, 8, "Payments/Credits"), (280, 740, 8, "Purchases/Debits"), (400, 740, 8, "Total Amount Due"),
             (40, 726, 8, "10,000.00"), (160, 726, 8, "10,000.00"), (280, 726, 8, "2,497.50"), (400, 726, 8, "2,497.50"),
             (40, 700, 8, "Date"), (110, 700, 8, "Transaction Details"), (400, 700, 8, "Amount (Rs.)")]
    rows = [("03/11/2026", "AMAZON PAY INDIA", "1,499.00 Dr"), ("07/11/2026", "UBER INDIA", "349.50 Dr"),
            ("12/11/2026", "PAYMENT RECEIVED - THANK YOU", "10,000.00 Cr"), ("20/11/2026", "NETFLIX.COM", "649.00 Dr")]
    y = 684
    for d, desc, amt in rows:
        cells += [(40, y, 8, d), (110, y, 8, desc), (400, y, 8, amt)]
        y -= 14
    return [cells]

if __name__ == "__main__":
    base = "testdata/statements/"
    plain = pdf(bank_pages())
    open(base + "bank_nov.pdf", "wb").write(plain)
    # Password = date of birth as DDMMYYYY (01/01/1990).
    open(base + "bank_nov_locked.pdf", "wb").write(encrypt(plain, "01011990", "AES-256"))
    # Password = first four letters of the name in lower case + DDMM of birth.
    open(base + "card_nov_locked.pdf", "wb").write(encrypt(pdf(card_pages()), "kair0101", "AES-128"))
    # Like NSE's funds/securities balance mail: a random open password, the PAN as owner password.
    open(base + "bank_nov_ownerpw.pdf", "wb").write(encrypt(plain, "x9Qz7random", "RC4-40", owner="ABCDE1234F"))
