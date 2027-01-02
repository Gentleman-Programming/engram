import sqlite3, os, shutil, datetime

db = os.path.expanduser("~/.engram/engram.db")
ts = datetime.datetime.now().strftime("%Y%m%d%H%M%S")
backup = f"{db}.reset-sync-erpperu2.{ts}.bak"
shutil.copy2(db, backup)
print("backup created:", backup)

con = sqlite3.connect(db)
cur = con.cursor()
cur.execute("""
UPDATE sync_mutations
SET acked_at = NULL
WHERE target_key = 'cloud' AND project = 'erpperu2-automation' AND acked_at IS NOT NULL
""")
print("mutations reset:", cur.rowcount)
con.commit()
con.close()
print("done")