# A round

`bmesh ideate <repo>` prints the round's node and its threads. A thread's pitch is its `done` line: `bmesh status <round path>` lists the threads, and `bmesh status <thread path>` shows each one's. Give the pitch as it arrives. One idea of theirs to spec at length: `bmesh ideate <repo> --idea --context -`.

Map their answer to the newest pitch they saw:

- "1 and 3" builds those: a spec by rung 5 ([leads.md](leads.md)), an XS or S line with no spec by rung 3 ([make-it-here.md](make-it-here.md));
- "2 no, <why>" is `bmesh spec set --repo <repo> --id NNN --status rejected --field reason="<why>" --land`;
- "4 later" the same with `--status later`.

Decline a spec a live lead is building only once they've said to stop it. A number that could mean two things: ask in one line.
