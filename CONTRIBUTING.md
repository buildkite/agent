# Contributing to the Agent

The Buildkite Agent is open source so you can see what runs on your infrastructure, investigate problems and help improve the Agent for everyone who uses it.

## What we welcome

We prioritise contributions that solve problems people encounter when using the Agent. For example:

- Report a bug that interrupted a build, or send a fix.
- Suggest an improvement to a workflow you use or an integration you maintain.
- Correct a misleading example or a command that didn't work as documented.
- Pick up an issue where a maintainer has asked for help.

You don't need to write code to help. Tell us what you were trying to do, what happened and how it affected you. Steps to reproduce the problem and any workaround you've found are especially helpful.

**If you suspect a security vulnerability**, contact [security@buildkite.com](mailto:security@buildkite.com) before sharing sensitive details publicly. You don't need evidence that anyone has exploited it.

## Before you start

Every change takes time to review, test and maintain. Please avoid opening issues or pull requests for:

- Findings from unsolicited source audits or automated scans that don't show how the problem affects Agent users.
- Hypothetical edge cases that you can reproduce in a test but haven't connected to a build or workflow.
- Cosmetic refactors, spelling-only changes or tests added solely to increase coverage.

For a new feature or a substantial change to how the Agent works, please open an issue to discuss the problem with us before writing code. If you're unsure whether we'd accept a change, you're welcome to ask first.

## Using AI tools

You're welcome to use AI tools to investigate a problem, write a fix or improve documentation. Please don't use them to search for hypothetical issues to submit. The same guidelines apply however you found the problem.

Make sure you understand the change, verify that it solves the problem and be ready to answer questions about it. Follow the disclosure guidance in the [pull request template](.github/pull_request_template.md).

## Opening a pull request

1. Fork this repo
1. Create a feature branch with a nice name (`git checkout -b my-new-feature`)
1. Write your code!
    - Make sure your code is correctly formatted by running `go tool gofumpt -extra -w .`, and that the tests are passing by running `go test ./...`
1. Commit your changes (`git commit -am 'Add some feature'`)
    - In an ideal world we have [atomic commits](https://www.pauline-vos.nl/atomic-commits/) and use [Tim Pope-style commit messages](https://tbaggery.com/2008/04/19/a-note-about-git-commit-messages.html), but so long as it's clear what's happening in your PR, that's fine. We try to not be super persnickety about these things.
1. Push to your branch (`git push origin my-new-feature`)
1. Create a pull request for your branch. Make sure that your PR has a nice description (fill in the template), and that it's linked to any relevant issues.

## What happens next

We weigh the impact on Agent users against the ongoing cost of maintaining a change. We may ask for more context, suggest another approach or close an issue or PR without a detailed review, even if the proposed fix is technically correct. We'll aim to explain why, and you're welcome to tell us if we've missed something.

We aim to respond to PRs within a week, though other work sometimes gets in the way. If you haven't heard from us, feel free to follow up on GitHub or Slack, or email support@buildkite.com.

For security reasons, a maintainer reviews PRs from forks before starting a CI build.
