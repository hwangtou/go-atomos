"""Single-account storage fixture. Only the recovery hook can claim a writer."""
import os
import sqlite3
import sys
from pathlib import Path

os.umask(0o077)
path, operation, *args = sys.argv[1:]
# Fixed-width decimal TEXT preserves all uint64 fences, including values
# that would overflow a signed SQLite INTEGER.
def token(raw):
    n = int(raw)
    if not 0 < n < 2**64:
        raise ValueError("invalid generation")
    return f"{n:020d}"


def run(db):
    if operation == "copy":
        dst = Path(args[0])
        dst.touch(exist_ok=False, mode=0o600)
        dest = sqlite3.connect(dst)
        try:
            db.backup(dest)
            if dest.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
                raise ValueError("backup integrity")
        finally:
            dest.close()
        return
    fence, incarnation, value = args
    key = token(fence), token(incarnation)
    if operation == "create":
        db.execute("""CREATE TABLE ledger (
          id INTEGER PRIMARY KEY CHECK(id=1), fence TEXT NOT NULL,
          incarnation TEXT NOT NULL, balance INTEGER NOT NULL CHECK(balance>=0))""")
        db.execute("INSERT INTO ledger VALUES(1,?,?,?)", (*key, int(value)))
    elif operation == "claim":
        # Permit repeat preparation only for the identical activation.
        cur = db.execute("""UPDATE ledger SET fence=?, incarnation=?
          WHERE id=1 AND balance=? AND
          (fence < ? OR (fence=? AND incarnation=?))""",
                         (*key, int(value), key[0], *key))
        if cur.rowcount != 1:
            sys.exit(3)
    elif operation == "increment":
        cur = db.execute("""UPDATE ledger SET balance=balance+1
          WHERE id=1 AND fence=? AND incarnation=? AND balance=?""",
                         (*key, int(value)))
        if cur.rowcount != 1:
            sys.exit(3)
    else:
        raise ValueError("unknown operation")
    print(db.execute("SELECT balance FROM ledger WHERE id=1").fetchone()[0])


if operation == "create":
    Path(path).touch(exist_ok=False, mode=0o600)
db = sqlite3.connect(Path(path).resolve().as_uri() + "?mode=rw", uri=True)
try:
    db.execute("PRAGMA synchronous=FULL")
    with db:
        run(db)
finally:
    db.close()
