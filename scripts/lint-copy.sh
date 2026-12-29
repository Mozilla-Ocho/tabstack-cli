#!/usr/bin/env bash
#
# lint-copy.sh — enforce Tabstack voice rules that are mechanical enough to catch
# automatically, so they never reach human review:
#
#   1. No em dash (U+2014, "—") or horizontal bar (U+2015, "―") in user-facing
#      docs or Go source. Use a comma, colon, or a sentence split instead. The en
#      dash (U+2013, "–") is deliberately left alone: it is the correct character
#      for the numeric ranges the docs already use ("~1–5s", "1–100").
#   2. No "scrape"/"scraper"/"scraping" in docs or Go source. Tabstack does
#      structured extraction and browser automation; the scraper framing is a
#      third-party SEO surface this repo is not.
#
# Scope, by rule:
#   dashes:      *README.md, *AGENTS.md, *.go
#   banned term: *.md (CLAUDE.md included), *.go
#
# CLAUDE.md is exempt from the dash rule only: it carries machine-facing
# instructions with intentional em dashes, whereas the other docs are prose held
# to the voice rules. openapi.yaml is out of scope entirely: it is an export of
# the server's spec (its prose cites server-side source files), so local edits
# would be overwritten on the next re-export.
#
# Untracked-but-not-ignored files are scanned too (`git grep --untracked`), so a
# brand new file fails here rather than after `git add` in CI.
#
# Uses `git grep` for both the file selection and the match, so pathspecs, NUL
# safety, and error reporting are git's problem, not the shell's. git grep exits
# 1 for "no match" and >1 for a real failure, which is what makes this gate fail
# closed: any git-level error (not a repo, dubious ownership, missing git) exits
# 2 instead of silently reporting clean. A per-file failure (an unreadable path)
# is only reported on stderr and still exits 1, so anything on stderr is an
# error too: a file the scan could not read must never count as clean.
#
# Output-shaping git config is neutralised explicitly (--no-color, --no-column):
# a contributor's `grep.column` would otherwise shift the record fields and
# break the escape hatch below.
#
# To intentionally allow one of these on a specific line, append the marker
#   lint-copy: allow
# inside a comment that is real for that file type: "//" for Go, "<!-- ... -->"
# for Markdown. A "//" that is part of a URL ("https://") does not count, and a
# Markdown comment does not exempt a Go line (or the reverse). The match is
# textual: a "//" inside a Go string literal, or a full "<!-- ... -->" inside a
# Markdown code span, still counts, so review any line that carries the marker.

set -euo pipefail

cd "$(dirname "$0")/.."

fail=0

# strip_allowed drops "path:line:content" records carrying the "lint-copy: allow"
# escape hatch, honouring only the comment syntax that is real for that path's
# file type.
strip_allowed() {
	awk '
	{
		p = index($0, ":")
		path = substr($0, 1, p - 1)
		rest = substr($0, p + 1)
		q = index(rest, ":")
		content = substr(rest, q + 1)

		allow = 0
		if (path ~ /\.go$/)
			allow = (content ~ /(^|[^:])\/\/.*lint-copy: allow/)
		else if (path ~ /\.md$/)
			allow = (content ~ /<!--.*lint-copy: allow.*-->/)

		if (!allow)
			print
	}'
}

# scan PATTERN DESCRIPTION PATHSPEC... — search the pathspecs for PATTERN, print
# DESCRIPTION and the hits (minus allowed lines), and flag failure. Any git-level
# error, whole-invocation or per-file, aborts with exit 2 rather than passing.
scan() {
	local pattern=$1
	local desc=$2
	shift 2
	local out status errfile errs icase=-i
	[ -z "${SCAN_CASE_SENSITIVE:-}" ] || icase=--no-ignore-case
	errfile=$(mktemp "${TMPDIR:-/tmp}/lint-copy.XXXXXX")
	if out=$(git grep --no-color --no-column --untracked -I "$icase" -nE -e "$pattern" -- "$@" 2>"$errfile"); then
		status=0
	else
		status=$?
	fi
	errs=$(cat "$errfile")
	rm -f "$errfile"
	# >1 is a whole-invocation failure; anything on stderr is a per-file one
	# (git grep still exits 1 for those), and both mean the scan is incomplete.
	if [ "$status" -gt 1 ] || [ -n "$errs" ]; then
		echo "lint-copy: git grep failed (exit $status) while scanning for: $desc" >&2
		if [ -n "$errs" ]; then
			printf '%s\n' "$errs" >&2
		fi
		exit 2
	fi
	[ -n "$out" ] || return 0
	out=$(printf '%s\n' "$out" | strip_allowed)
	if [ -n "$out" ]; then
		echo "$desc"
		echo "$out"
		fail=1
	fi
}

# Em dash and horizontal bar: user-facing docs plus Go source (help/error text;
# neither has any business in Go source anyway).
scan '—|―' 'Em dash (U+2014) or horizontal bar (U+2015) found; use a comma, colon, or a sentence split:' \
	'*README.md' '*AGENTS.md' '*.go'

# Banned term: docs plus Go source (command help and error strings are copy too).
scan 'scrap(e|er|ing)' 'Banned term (scrape/scraper/scraping); prefer "extract"/"automate":' \
	'*.md' '*.go'

# Leading word in flag usage and error strings.
#
# fang renders help and errors through titleFirstWord, which runs cases.Title
# over the FIRST word only. That silently mangles anything that must keep its
# own casing: "API key" prints as "Api key", "JSON schema" as "Json schema",
# "per-page" as "Per-Page", and worst of all "--schema and ..." prints as
# "--Schema and ...", which is a flag name the user cannot paste back.
#
# There is no fang option to turn this off, so the rule is: no user-facing
# string may START with a flag name, an acronym, or a hyphenated lowercase word.
# Reword instead ("key for the product API", "schema as JSON", "pass --schema or
# --schema-name, not both"). Mid-string is unaffected and needs no change.
#
# Test files are excluded: their assertion messages are not user facing.
#
# Known blind spot: a format string starting with a verb ("%s needs ...") hides
# whatever gets substituted in, so a message leading with a command path or flag
# still slips through. Prefer wording that puts a literal word first.
ACRONYM='API|JSON|URL|ID|HTTP|HTTPS|CLI|MCP|TOML|SSE|OAuth|PKCE|NDJSON|TTY|XDG'
# Each alternative requires a trailing space, so only a leading *word* counts.
# That distinguishes a usage string or sentence ("--schema and --schema-name
# are ...") from a bare label passed as an argument ("--data"), which is a
# single token, never rendered first, and so never title-cased.
LEAD="(--[a-z][a-z0-9-]* |($ACRONYM) |[a-z]+-[a-z]+ )"

# scan_cs: as scan, but case sensitive. The leading-word rules need exact
# casing: "API" must not also match "api", and a lowercase "sign-in" must not
# also match a capitalised "Sign-in" in prose.
scan_cs() { SCAN_CASE_SENSITIVE=1 scan "$@"; }

scan_cs "(errors\.New|fmt\.Errorf)\(\"$LEAD" \
	'Error string starts with a flag name, acronym, or hyphenated word; fang will title-case it (e.g. "--schema" -> "--Schema"). Reword the first word:' \
	'*.go' ':(exclude)*_test.go'

scan_cs ", \"$LEAD[^\"]*\"\)" \
	'Flag usage string starts with a flag name, acronym, or hyphenated word; fang will title-case it (e.g. "API key" -> "Api key"). Reword the first word:' \
	'*.go' ':(exclude)*_test.go'

if [ "$fail" -eq 0 ]; then
	echo "lint-copy: clean"
fi

exit $fail
