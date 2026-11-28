---
name: sync
description: Levels a registry repo's checkouts across the mesh's boxes with bmesh repo sync, showing first what each box would do. Use when the operator asks to sync or level repos, push one everywhere, or whether the boxes are level.
---

# Sync

`bmesh repo sync` levels this box's checkout of a repo against origin and tells every box, whose daemon then fast-forwards its own. A box never moves a checkout that's dirty, on another branch or diverged, and a secure box holds a repo its sessions load plugins from until the operator approves it there. Every box also levels on its own when a repo lands, when it wakes, and every 15 minutes, so a sync is for now.

1. **Which repos?** "Sync my repos" is every repo (no name). A named one is matched against `bmesh repo list` (its name, or the repo its `remote` points at); ask only when two rows match, or when no repo is named and "all" isn't said.
2. **What would it do?** `bmesh repo sync [<repo>] --dry-run` for this box. For the other boxes, `bmesh box list --json`: each box's `ReposJSON` holds every repo as its disk has it (`cloned`, `head`, `branch`, `dirty`), and `Online` says whether it takes the sync now (an asleep box takes it when it wakes). A dirty checkout or one on another branch won't move; mark the `secure` boxes. Show one short row per box and repo.
3. **Run it once:** `bmesh repo sync` or `bmesh repo sync <repo>`. It prints `<repo>: main <sha8>; every box levels to it` per repo, or why this box's checkout didn't move.
4. **Report per box**, from `bmesh box list --json` a minute later, and `bmesh status`'s `needs you:` lines: what moved (its head now the synced one); what's held (an `approval <id> on <box>` line: the operator runs `bmesh box approve <id>` on that box); what didn't move and why (a dirty or diverged checkout is the operator's to settle: never stash, reset or merge it here); and which boxes are asleep.

End with one line: how many checkouts moved on how many boxes, and what waits on the operator (approvals at a secure box, checkouts to settle, boxes asleep), each named in plain words.
