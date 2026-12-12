---
name: kb-open
description: Open the knowledge base of the Mini Gateway project this folder is linked to in the browser, read only, through a one-time local link (minigw serve gateways). Use when the user says "open the knowledge base", "show the KB in the browser", "odpri KB", "odpri bazo znanja" or "pokaži bazo znanja v brskalniku".
argument-hint: "[<project>]"
allowed-tools: Bash(${CLAUDE_PLUGIN_DATA}/bin/minigw kb open), Bash(${CLAUDE_PLUGIN_DATA}/bin/minigw kb open [a-z0-9]*), Bash(${CLAUDE_PLUGIN_DATA}/bin/minigw --version)
---

Opens a page in the user's default browser with the notes of ONE project: the list, search (the same hits as `minigw kb search`, including the project's team notes and the projects it depends on, each marked where it comes from), one note with its class, author, date, revision and its earlier revisions. The page is read only: no writing, no submissions, no review.

Run `"${CLAUDE_PLUGIN_DATA}/bin/minigw" kb open` in the current folder (or `kb open <project>` when the user names another project) **in the background** (`run_in_background`): the command keeps running while the page is open and ends by itself when the user signs out on the page, after 30 idle minutes, or after 8 hours. Do not wait for it and do not poll it.

Then tell the user in one or two sentences, in the user's language: the browser was asked to open the knowledge-base page (if no page appears, they can run `minigw kb open --print` in their own terminal); the page closes by itself after 30 idle minutes (or with "Sign out" on the page), and closing this Claude Code session ends it too; to open it again ask again. The page itself is in Slovenian or English, as the browser asks.

- The link is a one-time secret, valid for 60 seconds. Never print it, never ask for it, never pass `--print` yourself: `--print` is for a person who opens the link by hand on the same computer.
- If it ends saying "someone else on this computer may have used the link", tell the user exactly that and suggest opening it again.
- If the command answers at once with an error (the folder is not linked, the gateway does not offer the page, no access), show that line to the user. "Not linked": `/minigw:project link <slug>`. "Does not offer the page" / "needs minigw serve": the gateway is the Mac app or an older version; the CLI commands (`/minigw:notes`) still work.
- Over SSH or in a container without a desktop, the browser cannot open: say that the page works on the computer where the browser is (run `minigw kb open` there).
- Not available inside an agent run.
