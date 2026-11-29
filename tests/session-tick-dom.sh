#!/usr/bin/env bash
# A running machine's card, between reads: the hours and rupees go on counting
# from the clock here (they once froze at the last read - "Up 2h 50m" six hours
# in), and past the session limit it says the watchdog's 5 minutes, not "now",
# then reads the machine once to show it stopped - once per deadline, not a poll.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
T=$(mktemp -d); pass=0; fail=0
trap 'rm -rf "$T"' EXIT
export HOME="$T"

contains() { if [[ $2 == *"$3"* ]]; then echo "  ok   $1"; pass=$((pass+1));
             else echo "  FAIL $1: output lacks '$3'"; fail=$((fail+1)); fi; }
check()    { if [[ $2 == "$3" ]]; then echo "  ok   $1"; pass=$((pass+1));
             else echo "  FAIL $1: got '$2' want '$3'"; fail=$((fail+1)); fi; }

# shellcheck source=tests/lib/browser.sh
source tests/lib/browser.sh
BROWSER=$(find_browser)
[[ -n $BROWSER ]] || { echo "  (no chromium - skipped; tools/dev/install-browser.sh installs one)"; echo "session-tick-dom: 0 passed, 0 failed"; exit 0; }

mkdir -p "$T/r"
cp -r app/renderer/index.html app/renderer/js "$T/r/"
cp app/renderer/*.css "$T/r/"
cp -r app/renderer/fonts "$T/r/" 2>/dev/null || true

cat > "$T/r/stub.js" <<'STUB'
window.__errs = [];
window.__ran = [];
addEventListener('error', e => window.__errs.push(e.message));
addEventListener('unhandledrejection', e => window.__errs.push('reject: ' + e.reason));
window.ayis = {
  run: (args) => { window.__ran.push(args.join(' ')); window.__lastId = (window.__lastId || 0) + 1;
                   return Promise.resolve({ ok: true, id: window.__lastId }); },
  answer: () => Promise.resolve(true), cancel: () => Promise.resolve(true),
  busy: () => Promise.resolve([]),
  onEvent(cb) { window.__emit = (id, event) => cb({ id, event }); return () => {}; },
};
STUB

cat > "$T/r/probe.js" <<'PROBE'
(async () => {
  const out = [];
  const sleep = (ms = 0) => new Promise(r => setTimeout(r, ms));
  const realNow = Date.now.bind(Date);
  let skew = 0;
  Date.now = () => realNow() + skew;
  try {
    await sleep(300);
    // A card as render draws it: the Up line and the countdown, then the clock
    // moves on three hours with no read in between.
    const launched = new Date(realNow() - 3 * 3600000).toISOString();
    const ends = new Date(realNow() + 3 * 3600000).toISOString();
    const host = document.createElement('div');
    const up = document.createElement('p'); up.dataset.up = launched; up.dataset.rate = '64';
    const lim = document.createElement('p'); lim.dataset.ends = ends; lim.dataset.launched = launched; lim.dataset.rate = '64';
    host.append(up, lim); document.body.append(host);
    tickSessions();
    out.push('AT 3H | ' + up.textContent);
    skew = 3 * 3600000 + 60000;
    tickSessions();
    out.push('AT 6H | ' + up.textContent + ' | ' + lim.textContent);
    const reads = () => window.__ran.filter(a => a === 'status --json').length;
    const before = reads();
    // Past the watchdog's check, plus a margin: one read, and only one.
    skew = 3 * 3600000 + 8 * 60000;
    tickSessions(); tickSessions();
    await sleep(50);
    out.push('REREAD | ' + (reads() - before));
  } catch (e) { out.push('THREW | ' + e.message); }
  out.push('ERRORS | ' + window.__errs.join(' / '));
  const pre = document.createElement('pre'); pre.id = 'probe-out'; pre.textContent = out.join('\n');
  document.body.append(pre);
})();
PROBE

python3 -I - "$T/r" <<'PY'
import pathlib, sys
p = pathlib.Path(sys.argv[1]) / "index.html"
t = p.read_text()
t = t.replace('<script src="js/core.js"', '<script src="stub.js"></script>\n<script src="js/core.js"', 1)
t = t.replace('</body>', '<script src="probe.js"></script>\n</body>', 1)
p.write_text(t)
PY

"$BROWSER" --headless --disable-gpu --no-sandbox --lang=en-IN --window-size=1280,900 \
  --virtual-time-budget=8000 --dump-dom "file://$T/r/index.html" > "$T/dom.html" 2>/dev/null
OUT=$(python3 -I -c '
import sys, re, html
m = re.search(r"<pre id=\"probe-out\">(.*?)</pre>", sys.stdin.read(), re.S)
print(html.unescape(m.group(1)) if m else "NO PROBE OUTPUT")' < "$T/dom.html")
[[ $OUT == *"NO PROBE OUTPUT"* ]] && { echo "  FAIL the page did not render"; echo "session-tick-dom: 0 passed, 1 failed"; exit 1; }
row() { grep -m1 "^$1 " <<<"$OUT" || true; }

echo "1. the Up line counts on between reads"
check    "three hours in"                 "$(row 'AT 3H')" "AT 3H | Up 3h 0m · ₹192 so far"
contains "  six hours in, with no read"    "$(row 'AT 6H')" "Up 6h 1m · ₹385 so far"
echo "2. past the limit"
contains "it says the watchdog's 5 minutes" "$(row 'AT 6H')" "Session limit reached: switching off within 5 minutes"
check    "  and reads the machine once"    "$(row REREAD)" "REREAD | 1"

check    "no errors"                       "$(row ERRORS)" "ERRORS | "

echo "session-tick-dom: $pass passed, $fail failed"
(( fail == 0 ))
