"""Builds the synthetic contract-note PDFs in this folder. Dev-only: needs `pip install pypdf cryptography`.

Run from the repo root: python testdata/contractnotes/make_pdfs.py
It reuses the PDF writer of testdata/statements/make_pdfs.py. The PDFs hold only the text layer's
"Label : value" lines (the tables come from docling in production, and from nj_docling.md in the
tests' fake docling). All names, numbers and the password are made up: the password is the PAN.
"""
import importlib.util
import pathlib

here = pathlib.Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("statement_pdfs", here.parent / "statements" / "make_pdfs.py")
stmt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(stmt)


def nj_pages():
    lines = [
        (14, "NJ INDIA INVEST PRIVATE LIMITED"),
        (11, "CONTRACT NOTE CUM TAX INVOICE"),
        (9, "Contract Note No : 900123"),
        (9, "Name of the Client : ASHA TESTER"),
        # NJ's UCC value is orphaned from its label in docling's output; the text layer keeps it.
        (9, "UCC & Client Code : 9990004321"),
        (9, "Trade Date : 25/08/2025"),
        (9, "PAN of Client : ABCDE1234F"),
    ]
    y = 800
    cells = []
    for size, text in lines:
        cells.append((40, y, size, text))
        y -= 22
    return [cells]


if __name__ == "__main__":
    plain = stmt.pdf(nj_pages())
    (here / "nj_note.pdf").write_bytes(plain)
    # Password = the investor's PAN.
    (here / "nj_note_locked.pdf").write_bytes(stmt.encrypt(plain, "ABCDE1234F", "AES-256"))
