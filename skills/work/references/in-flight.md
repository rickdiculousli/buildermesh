# Leads in flight, and what's waiting

## Their words for a lead

From this chat, which speaks as the box:

- anything for it to hear: `bmesh node send <path> "<their words>"`;
- "hold X" is `bmesh hold <path> --gate now --text "<their words>"` ("hold land on X" without `--gate`; "land none until I say" is `build --hold land`);
- "release X" for a held lead is `bmesh release <path>`;
- "stop X" is `bmesh node stop <path>`, never a message: mail wakes a thread;
- "wipe X" is a stop, then `bmesh node forget <path>`, which removes its worktree only when it is clean and merged and says what it kept.

A lead's or a thread's report is its state line: `bmesh status <path>`.

## What's building, what's waiting on me

`bmesh status`, its `needs you:` lines first. An approval (`approval <id> on <box>: <summary>`) is the operator's: name it and the `bmesh box approve <id>` they run in a terminal on that box; never run it yourself. Then its `steps:` lines (`bmesh spec steps NNN --repo <repo>` lists one spec's), then any `bmesh update --notice` line word for word.
