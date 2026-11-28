---
name: prune
description: Removes the worktrees and branches the mesh has finished with, dry run first. Use when the operator asks to clean up or prune worktrees, or to free disk.
---

# Prune

Look before you cut. `bmesh repo prune` is a dry run until `--apply`, and judges this box's worktrees by its own nodes: one whose node is done (or gone from the hub), clean and merged goes, and so do local `bmesh/*` branches git deletes as merged; each row says keep or remove with its reason. A runner's own worktrees (T3's) are its to clean and never touched. Every box's daemon also prunes its done worktrees on its own once they are a week old (`[prune] after`).

1. `bmesh repo prune`, or `bmesh repo prune <repo>` when one is named. Show what would go (path, branch, why), and in one line what stays and the commonest reasons (`uncommitted changes`, `unmerged`, `node <state>`). A `refused:` is reported as printed, never retried.
2. Nothing to remove: stop. Otherwise run the same command with `--apply`: a merged, clean worktree loses nothing that isn't on a branch or a remote, so the dry run you showed is the check.
3. Report what was removed, what was kept and why. Another box's worktrees are its own to prune: a node there is removed with `bmesh node forget <path>`, which its box judges the same way.

End with one line: how many worktrees and branches were removed, and what waits on the operator (a refusal, a worktree kept for a reason only they can settle, such as uncommitted work), each named in plain words.
