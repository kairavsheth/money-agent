"""Builds the synthetic document PDFs in this folder (invoices, a broker ledger, a dividend
intimation, an exchange trade confirmation). Dev-only: needs `pip install pypdf`.

Run from the repo root: python testdata/documents/make_pdfs.py
It reuses the PDF writer of testdata/statements/make_pdfs.py. Every name, number and amount is
made up.
"""
import importlib.util
import pathlib

here = pathlib.Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("statement_pdfs", here.parent / "statements" / "make_pdfs.py")
stmt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(stmt)


def page(lines, size=9):
    y, cells = 800, []
    for text in lines:
        cells.append((40, y, size, text))
        y -= 16
    return [cells]


INVOICE = [
    "TAX INVOICE",
    "BRICKWORKS TOYS PRIVATE LIMITED",
    "GSTIN : 29AAAAA0000A1Z5",
    "Bill No : BWT-2026-00417",
    "Date : 25-Nov-2026",
    "Customer Name : ASHA TESTER",
    "Description              Qty      Amount",
    "Star Cruiser Mini Build    1      399.00",
    "Space Rover Mini Build     1      399.00",
    "Sub Total                         798.00",
    "INVOICE TOTAL : 798.00",
    "Payment Details :",
    "BY Points                         271.00",
    "BY CreditCard                     527.00",
    "Card No.: XXXX4321",
]

RECEIPT = [
    "PAYMENT RECEIPT",
    "Synthetic Life Insurance Corporation",
    "Receipt No : R-55120",
    "Date : 02-Dec-2026",
    "Policy No : XXXXXX9911",
    "Renewal premium received with thanks : Rs. 12,450.00",
]

LEDGER = [
    "SYNTHETIC BROKING LIMITED",
    "Capital Market Statement of Account",
    "UCC : 7700123",
    "From 01/11/2026 To 07/11/2026",
    "Date        Particulars                 Debit      Credit",
    "03/11/2026  Funds received                         5,000.00",
    "05/11/2026  Bill CM 2026215                1,250.40",
    "Net position as at 07/11/2026 :  3,749.60",
]

DIVIDEND = [
    "Synthetic Paints Limited",
    "Dividend Credit Intimation",
    "Folio / DP ID-Client ID : XXXXXXXX6802",
    "Interim Dividend for FY 2026-27",
    "Gross Dividend (Rs.) : 1,370.00",
    "TDS Deducted (Rs.) : 137.00",
    "Net Dividend (Rs.) : 1,233.00",
    "The net dividend has been credited to your bank account on 14-Nov-2026.",
]

TRADES = [
    "National Synthetic Exchange",
    "Trades executed on 12-Nov-2026",
    "Trading Member : SYNTHETIC BROKING LIMITED",
    "UCC : 7700123",
    "Trade Date   Symbol      Buy/Sell   Quantity   Price",
    "12-Nov-2026  SYNTHCO     Buy        10         1,520.50",
    "12-Nov-2026  TESTINFRA   Sell       5          210.00",
]

LETTER = [
    "Synthetic Paints Limited",
    "Dear Member,",
    "Thank you for your continued support over the year.",
    "With warm regards, the Company Secretary",
]

if __name__ == "__main__":
    for name, lines in [("invoice", INVOICE), ("receipt", RECEIPT), ("ledger", LEDGER), ("dividend", DIVIDEND), ("trades", TRADES), ("letter", LETTER)]:
        (here / f"{name}.pdf").write_bytes(stmt.pdf(page(lines)))
