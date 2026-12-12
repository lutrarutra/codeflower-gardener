Upgrade `@earendil-works/pi-coding-agent` and `@earendil-works/pi-tui` to {{target}}.

1. Pin both packages to {{target}} in `package.json` and update `package-lock.json` with
   `npm install --ignore-scripts`.
2. Find out what changed upstream between the old version and {{target}}: the changelog, and
   `npm diff --diff=@earendil-works/pi-coding-agent@<old> --diff=@earendil-works/pi-coding-agent@{{target}}`
   for the parts of its API this extension uses (grep `src/` for its imports).
3. Rebase `patches/` onto the new version (`npx patch-package`), or remove a patch that upstream
   made unnecessary.
4. Adapt the extension to API changes, then run `make ci` and fix what fails.

In the summary, list the upstream changes that matter to this extension and what you changed for
each. If the upgrade needs a decision (a removed feature, a changed behaviour users will notice),
make the smallest safe change, and say clearly what needs deciding.
