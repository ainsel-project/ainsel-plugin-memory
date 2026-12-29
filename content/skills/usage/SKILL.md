---
name: usage
description: How an agent uses its own memory — when to search what you already know, when to store a fact worth keeping, how to phrase a search, and that every memory belongs to the agent that wrote it.
---

# Using your memory

You have persistent memory: the facts, decisions and conventions that outlive
this run, carried into the next one. Three tools are the whole of it, and the
only supported path — there is no address to configure, no key to pass and no
request to build. The plugin holds all of that, and every call is scoped to you
automatically, from the identity of the run that is asking.

What you store is yours alone. Another agent cannot read it, and you cannot
store a memory on another agent's behalf: there is no argument to try, and a
later run of yours will find what this run left.

## The three tools

- `search_memories` — the semantic lookup over what you have stored. The one you
  will use most.
- `list_memories` — what you have stored, for when you want to look
  over it rather than hunt for one thing.
- `add_memory` — the only tool here that writes.

Nothing in this set edits or deletes. A memory that has gone wrong is corrected
by adding the fact as it now stands, not by removing the old one. Dream tools
(`get_dream_context`, `update_memory`, `merge_memories`, `delete_memories` and
the like) may appear in your tool list: they are for dreamer agents and will
refuse you, so don't call them.

## When to search

- **At the start of a task**, before you read anything else: one search with the
  task in your own words. It is cheaper than rediscovering what a previous run
  already learned.
- **Before you ask.** If you are about to ask a person what version we ship, or
  where the tests live, search first — they may have told you already, and asked
  you to remember.
- **Before you decide.** Before choosing a library, a naming scheme, or a
  structure, search for how the team decided before. A decision made twice,
  differently, is the expensive kind of mistake.
- **When a search comes back empty, believe it.** Search again with different
  words if the question matters; otherwise proceed and store what you learn.

## How to phrase a query

`search_memories` reads meaning, not keywords, so write a query as a question or
a short sentence — the way you would ask a colleague:

- Good: `what did we decide about the auth middleware, and why?`
- Poor: `auth middleware decision`

One idea per search; two questions are two searches. If a search returns nothing
useful, rephrase it rather than repeating it — say what you are looking for, not
the words you hope are stored. Use `limit` when you want a wider look (up to 20);
the default of 5 is right for a focused question.

## When to store

Store what would cost a later run real work to rediscover:

- **A decision, with its reason.** "We stayed on the shared HTTP client because a
  per-request client leaked connections in the load test." The reason is what
  makes the memory useful a month from now.
- **A convention you were told to follow.** Branch naming, commit format, which
  branch a deploy reads from — the rules a person had to tell you once.
- **A fact about this project that is not written down anywhere** — where a
  service actually runs, who owns what, which system is authoritative.
- **What you learned at the end of a task** — what you changed, where the tests
  for it live, what you would do differently.

Write one fact per call, as a statement in your own words, not as a transcript of
the conversation: "This repo builds with `make build`, and CI runs `make lint`
first" beats pasting the Makefile. A sentence or two is right. Add `metadata`
when it will narrow a later search, e.g. `{"project": "aic"}`.

Search before you store: if the fact is already there, adding it again only makes
the next search noisier.

## Never store

- Secrets of any kind — tokens, passwords, API keys, session cookies, or the
  contents of a credential file. Memory is kept to be read again; a secret in it
  is a secret in plain text.
- Anything you were told in confidence, and personal data about a person.
- The bulk of a file, a diff, or a log. Store the conclusion, not the evidence.
- What only matters inside this run — the file you are editing right now, the
  temporary branch name, the state of a build. It will be wrong by the next run,
  and a wrong memory is worse than no memory.

## Trust what you find, then check it

A memory says what was true when it was written. Prefer it over guessing, and
prefer the repository over the memory: if a memory names a file, a flag, or a
version, read that file before acting on it. When the two disagree, the
repository wins — and the correction is worth storing.
