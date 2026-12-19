# Nightshift patches for T3 Code

`web/t3code` points directly to a pinned upstream commit. Don't edit or commit
inside the submodule. If a Nightshift customization is needed, make commits in
a separate local checkout based on that pin, then run
`scripts/dev/t3code-source refresh /path/to/local/t3code` from Nightshift.
This exports the committed changes with `git format-patch`, checks that the
whole series applies to the pin, and replaces the previous series.

When moving to a new upstream pin, rebase those local commits onto that pin,
stage the updated submodule pointer, refresh the patches, and run
`make t3code-patches`. Existing files in the submodule are not modified by the
check or used as build inputs: the build exports the commit recorded in Git
and applies the patches to a clean copy in filename order.
