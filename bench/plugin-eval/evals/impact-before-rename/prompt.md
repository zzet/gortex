---
description: A "what breaks if" question fires the impact skill and names every caller.
max_turns: 25
timeout_seconds: 600
allowed_tools: [Read, Glob, Grep, Skill]
disallowed_tools: [Agent]
---

What breaks if I rename quote_total? Don't change anything yet. End with one line that starts with "Callers:" and lists the functions that call it directly, in alphabetical order, names only.
