Review this repository for security problems, and fix the ones with a clear, safe fix.

- Dependencies: run the ecosystem's audit (`npm audit`, `pip-audit`, `govulncheck ./...`,
  `cargo audit`) for each lockfile. Upgrade within the same major version where that fixes a
  known vulnerability and the tests still pass. List the rest with their advisories.
- Code: look for injection (SQL, shell, path traversal), secrets committed to the repository,
  unsafe deserialisation, missing authorisation checks, and weak cryptography. Check what you
  find before reporting it: no speculative findings.
- CI: workflows that run untrusted code with secrets (`pull_request_target`), unpinned
  third-party actions. Report these; do not change `.github/workflows/`.

The summary is the report: findings by severity, each with where it is, why it matters and what
you did or recommend. Say plainly when you found nothing serious.
