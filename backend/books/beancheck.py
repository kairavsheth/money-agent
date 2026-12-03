"""Run Beancount's checks on one file and print the result as JSON for the Go books check.

Usage: python3 beancheck.py BOOKS.beancount
Prints {"errors": [...], "balances": {"Account": "123.45", ...}} with each account's own INR balance.
"""
import json
import sys

from beancount import loader
from beancount.core import data, realization


def main(path):
    entries, errors, _options = loader.load_file(path)
    balances = {}
    for real in realization.iter_children(realization.realize(entries)):
        if not real.account:
            continue
        units = real.balance.get_currency_units("INR")
        if units.number:
            balances[real.account] = str(units.number)
    out_errors = []
    for e in errors:
        item = {"kind": type(e).__name__, "message": str(e.message).strip()}
        if isinstance(e.entry, data.Balance):
            item["account"] = e.entry.account
            item["date"] = e.entry.date.isoformat()
        out_errors.append(item)
    json.dump({"errors": out_errors, "balances": balances}, sys.stdout, sort_keys=True)


if __name__ == "__main__":
    main(sys.argv[1])
