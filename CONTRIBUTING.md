# Contributing to HAMi-WebUI

Thank you for your interest in contributing to HAMi-WebUI! We welcome all people who want to contribute in a healthy and constructive manner within our community.

This document is a guide to help you through the process of contributing to HAMi-WebUI.

## Become a contributor

You can contribute to HAMi-WebUI in several ways. Here are some examples:

- Contribute to the HAMi-WebUI codebase.
- Report and triage bugs.
- Write technical documentation and blog posts, for users and contributors.
- Help others by answering questions about HAMi-WebUI.


For more ways to contribute, check out the [Open Source Guides](https://opensource.guide/how-to-contribute/).

### Report bugs

Before submitting a new issue, try to make sure someone hasn't already reported the problem. Look through the [existing issues](https://github.com/Project-HAMi/HAMi-WebUI/issues) for similar issues.

Report a bug by [opening an issue](https://github.com/Project-HAMi/HAMi-WebUI/issues/new?labels=kind%2Fbug). Make sure that you provide as much information as possible on how to reproduce the bug.

Include the HAMi-WebUI version, installation mode, Kubernetes and HAMi
versions, browser, reproduction steps, expected and actual behavior, and
relevant browser console, network, or server logs. Remove credentials and
private cluster data before sharing logs.

### Suggest enhancements

If you have an idea of how to improve HAMi-WebUI, submit a [feature request](https://github.com/Project-HAMi/HAMi-WebUI/issues/new?labels=kind%2Fenhancement).

We want to make HAMi-WebUI accessible to even more people. [Open an issue](https://github.com/Project-HAMi/HAMi-WebUI/issues/new) to help us understand what we can improve.

### Write documentation

 We welcome your expertise and input as our body of technical content grows.


### Your first contribution

Unsure where to begin contributing to HAMi-WebUI? Start by browsing issues labeled `good first issue` or `help wanted`.

- [Good first issues](https://github.com/Project-HAMi/HAMi-WebUI/issues?q=is%3Aopen+is%3Aissue+label%3A%22good+first+issue%22) are generally straightforward to complete.
- [Help wanted](https://github.com/Project-HAMi/HAMi-WebUI/issues?q=is%3Aopen+is%3Aissue+label%3A%22help+wanted%22) issues are problems we would like the community to help us with regardless of complexity.

If you're looking to make a code change, see how to set up your environment for [local development](docs/contribute/developer-guide.md).

When you're ready to contribute, it's time to create a pull request.

### Pull request review and merge

1. Sign off every commit (`git commit -s`) to satisfy the Developer Certificate of Origin (DCO).
2. Wait for all required CI checks to pass.
3. A reviewer records the code review in GitHub and writes `/lgtm` when the change is ready.
4. An approver listed in the relevant `OWNERS` file approves the change. An approver can select **Approve** in the GitHub review and put `/lgtm` in the review body to grant both `lgtm` and `approved` in one step.
5. After the required checks and both labels are present, Tide merges the pull request through `hami-robot`.

Pull request authors do not approve or manually merge their own changes. A change authored by an approver still needs another approver. HAMi-WebUI uses Tide as its merge controller; do not enable GitHub native auto-merge for the same pull request. Review turnaround depends on maintainer availability, as the repository currently has a limited number of active maintainers.

## Where do I go from here?

- Set up your [development environment](docs/contribute/developer-guide.md).
