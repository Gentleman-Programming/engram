import sqlite3, os, shutil, datetime

db = os.path.expanduser("~/.engram/engram.db")
ts = datetime.datetime.now().strftime("%Y%m%d%H%M%S")
backup = f"{db}.repair-missing-session-directory.seq-4513.{ts}.bak"
shutil.copy2(db, backup)
print("backup created:", backup)

directory = r"E:\2026-II\gentle-ai"

con = sqlite3.connect(db)
cur = con.cursor()
cur.execute("""
UPDATE sync_mutations
SET payload = json_set(payload, '$.directory', ?)
WHERE seq = 4513 AND entity='session' AND op='upsert'
  AND ifnull(json_extract(payload,'$.directory'),'') = ''
""", (directory,))
cur.execute("""
UPDATE sessions SET directory = ?
WHERE id = 'fix-backup-tui-logging-20260427' AND ifnull(directory,'') = ''
""", (directory,))
con.commit()
print("done")
con.close()