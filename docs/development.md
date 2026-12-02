# Development notes

## Tests and the network

Tests listen and bind only on `127.0.0.1`. The macOS firewall asks the owner for permission for every unsigned program that accepts connections,
and a test process (`swiftpm-testing-helper`, a `go test` binary) is one. A test that really needs a socket outside loopback (a listener on every
address, a bind attempt on `0.0.0.0`) uses the signed utility instead:

- `Sources/MGTestNet` is the program `mg-test-net`: `listen <ipv4> <port> [--mode close|echo|hold] [--accept N] [--deadline S]` and
  `bind <ipv4> <port> [--reuseaddr] [--reuseport]`. It does network things only (no files, no commands), prints one JSON line per event and ends
  on stdin EOF or at the deadline.
- `scripts/test-net-install.sh` builds it, signs it with the Developer ID identity (as `build.sh`), bundles it as
  `Mini Gateway Test Net.app` with the fixed identifier `dev.trojar.minigateway.testnet` and installs it under
  `/Volumes/SAMSUNG990PRO/Mini Gateway Scratch/test-tools/`. Run it once per Mac (and after a change of `Sources/MGTestNet`); the firewall
  permission binds to the signed app and survives rebuilds. It refuses to run in CI.
- Swift tests use it through `TestNet` (`Tests/RouterCoreTests/TestNet.swift`): `TestNet.locate()` takes `MG_TEST_NET`, else the install
  location; on CI (`CI` is set; GitHub's runner has no firewall) the package's own unsigned build next to the test bundle. Without it the test fails
  with a hint naming the install script. A test never falls back to listening itself. Go tests can exec the same program.
- Guards: `NonLoopbackListenerGuardTests.swift` (Swift) and `client/nonloopback_guard_test.go` (Go) fail on a new `INADDR_ANY`, `"0.0.0.0"`,
  `"::"`, `getifaddrs` next to a bind, or a `net.Listen` without a loopback address in a test, unless the place is on the guard's allow-list with a
  reason.

## The knowledge-base page in a real browser (`minigw kb open`)

The Go tests (`client/kb_open_test.go`) speak HTTP to the relay; browser behaviour is checked by hand before a release with a
Playwright script that drives headless Chromium. It needs a browser, so it is not in the repository or in CI; it is kept with the
development build files. It starts a temporary `minigw serve` on `127.0.0.1`, puts a fake `open` first on `PATH` that only records
the forwarding file, and then checks in the browser:

- file → link → fragment → sign-in: the fragment is gone from `location.href` and the forwarding file is deleted;
- search with and without diacritics, a note, an older revision, "All notes", the second page;
- no script from a note runs (no dialog, no marker on `window`, no `javascript:` link in the page), and no console or CSP errors;
- the Sign out button (a real form submit): the request headers as the browser sent them, the relay exits 0;
- a second browser context with the used link: refused, the relay ends with "someone else may have used the link";
- a page on another loopback port: `fetch` with and without credentials, `no-cors`, an image and a form POST to the relay;
- `Accept-Language: sl` and `en`;
- the forwarding file after Ctrl-C, SIGTERM and SIGHUP, and an unused link.

Also checked: Ctrl-C, SIGTERM and SIGHUP before the sign-in delete the forwarding file, and a link nobody opens ends after 60 s
with the `--print` hint.

Run on 2026-12-02 with Chromium 158 (Playwright 1.65): all 22 checks passed. The first request from the forwarding file
carries `Sec-Fetch-Site: cross-site` and no cookie; the next page after the sign-in carries `Sec-Fetch-Site: same-origin` and the
Strict cookie. The sign-out POST carried `Origin` with the relay's own origin and `Sec-Fetch-Site: same-origin` (the page's
`Referrer-Policy: same-origin`). The first run found one bug, fixed since: the relay refused that cross-site first request;
only the static sign-in page now accepts it. Not run: macOS `open <file>` with the real default browser (the scripted browser
loaded the same file instead).
