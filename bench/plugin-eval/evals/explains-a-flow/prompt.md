---
description: A "how does X work" question goes to explore, not to a file-by-file read.
max_turns: 25
timeout_seconds: 600
allowed_tools: [Read, Glob, Grep, Skill]
disallowed_tools: [Agent]
---

How does checkout work in this repo? Walk me through what happens from submit_cart until the order is saved. End with one line that starts with "Path:" and lists the functions in the order they are called, names only.
