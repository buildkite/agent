## Description

<!--
- What problem are you trying to solve, and how are you solving it?
- What alternatives did you consider?
-->

## Context

<!--
How did you encounter the problem? Describe the effect on a build or workflow and any workaround. If you found it through source inspection or an automated scan, say so. If an existing issue covers this, link it and summarise the impact here.

Explain why this change is needed in the PR itself, so readers don't have to follow a link to understand it. Add supporting links where available; prefer the original issue or discussion over an AI coding session.

Use links the intended reviewers can read:
- For Buildkite-only review, internal Notion, Linear or Slack discussions and workspace-readable AI threads are useful supporting context. Keep the rationale understandable to readers outside Buildkite too.
- For external contributors or reviewers, use public sources, such as GitHub issues or discussions. Any linked AI session (Amp, Codex, Claude or another tool) should be publicly readable.

Check thread visibility before linking. Don't publish sensitive information to make a link accessible; omit links that can't be shared appropriately and summarise the non-sensitive rationale here instead.
-->

## Changes

<!--
List of what the PR changes. If the PR changes the CLI arguments, consider adding the output of the various levels of `buildkite-agent <subcomand> --help`.

Can skip if changes are simple or clear from the commit messages.
-->

## Public documentation
<!-- Replace CHOOSE ONE with one of:
- publish: Document and publish
- hold: Document, but do not publish yet
- not needed: Do not document -->
**Status:** CHOOSE ONE

## Testing
- [ ] Tests have run locally (with `go test ./...`). Buildkite employees may check this if the pipeline has run automatically.
- [ ] Code is formatted (with `go tool gofumpt -extra -w .`)

<!--
Note: if the tests fail to run locally, please let us know!
-->

## Affiliation (optional, external contributors)

<!--
If you're contributing from outside Buildkite and are comfortable sharing, let us know your company or organisation — it helps us prioritise review and may accelerate a response.
-->

## Disclosures / Credits

<!--
If you used AI in any way to produce this PR (beyond typo fixes or small amounts of tab-autocompletion), please describe the extent of the contribution here, and the tools used.
Feel free to claim credit for work _not_ done by an AI here too, or to give credit to others who helped in any meaningful way.

Examples:
 - "Claude Code wrote the unit tests, then I implemented the rest of the change"
 - "I consulted ChatGPT on potential approaches, then wrote the implementation myself"
 - "I used Gemini to write the code and Midjourney to produce the diagrams"
 - "Special thanks to the Wikipedia page on ANSI escape codes"
 - "I did not use AI tools at all"
-->
