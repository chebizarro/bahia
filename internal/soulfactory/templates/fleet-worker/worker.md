---
name: worker
description: "Build, test and land tasks routed to role:worker."
model: gpt-4o
tools: [read_file, write_file, git_status, git_diff, test_run, git_commit, git_push]
---
roles/worker/SKILL.md
