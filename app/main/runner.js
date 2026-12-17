'use strict';
// Runs ayis and turns its output into events. This module is the whole contract
// between the app and the engine, which is why it is plain Node and tested
// without Electron.
//
// The app never calls AWS. It runs ayis with AYIS_JSON=1 and renders what comes
// back: events on stderr, the command's own data on stdout, answers on stdin.
const { spawn } = require('node:child_process');
const readline = require('node:readline');
const path = require('node:path');

// ayis is one static program, so the same file runs everywhere: ./ayis on Linux and
// macOS, ayis.exe on Windows. (The app used to go through WSL there, back when the
// engine was a pile of bash scripts.)
function spawnArgs(repo, args) {
  if (process.platform === 'win32') {
    return { file: path.join(repo, 'ayis.exe'), argv: args, opts: { cwd: repo, windowsHide: true } };
  }
  return { file: './ayis', argv: args, opts: { cwd: repo } };
}

// run({repo, args, onEvent}) -> the child process.
// onEvent receives parsed events, plus {t:'raw'} for anything that is not one
// and {t:'exit', rc} at the end. A raw line is a command ayis ran talking - show
// it or ignore it, but never parse it as data.
function run({ repo, args, onEvent, env = {} }) {
  const { file, argv, opts } = spawnArgs(repo, args);
  const child = spawn(file, argv, {
    ...opts,
    env: { ...process.env, ...env, AYIS_JSON: '1' },
    stdio: ['pipe', 'pipe', 'pipe'],
    // Its own process group, so Stop can signal everything ayis started - aws,
    // ssh, provision.sh - the way Ctrl+C does in a terminal. Signalling the
    // child alone left those running.
    detached: true,
  });

  if (child.stdin) child.stdin.on('error', () => { /* child exited before stdin write */ });

  let settled = false;
  let exited = false;
  let exitRc = 1;
  let openStreams = 2;
  let graceTimer = null;
  const settle = rc => {
    if (settled) return;
    settled = true;
    if (graceTimer) { clearTimeout(graceTimer); graceTimer = null; }
    onEvent({ t: 'exit', rc: exited ? exitRc : rc });
  };
  const onStreamClose = () => {
    openStreams--;
    if (exited && openStreams <= 0) settle(exitRc);
  };

  const rlErr = readline.createInterface({ input: child.stderr });
  rlErr.on('line', line => {
    if (line.startsWith('{')) {
      try {
        const event = JSON.parse(line);
        if (event && typeof event.t === 'string') return onEvent(event);
      } catch { /* not an event after all */ }
    }
    onEvent({ t: 'raw', stream: 'stderr', text: line });
  });
  rlErr.on('close', onStreamClose);

  const rlOut = readline.createInterface({ input: child.stdout });
  rlOut.on('line', text => onEvent({ t: 'raw', stream: 'stdout', text }));
  rlOut.on('close', onStreamClose);

  child.on('error', err => {
    onEvent({ t: 'error', text: err.message });
    settle(127);                       // could not run it at all
  });
  // Wait briefly after 'exit' for readline to drain buffered stdout/stderr lines,
  // while still bounding the wait (250ms) so a detached grandchild holding stdio
  // open can never freeze the job forever.
  child.on('exit', (rc, signal) => {
    exited = true;
    exitRc = rc === null ? (signal === 'SIGINT' ? 130 : 1) : rc;
    if (openStreams <= 0) {
      settle(exitRc);
    } else if (!graceTimer) {
      graceTimer = setTimeout(() => settle(exitRc), 250);
    }
  });
  child.on('close', () => settle(1));
  return child;
}

// An ask event is answered with one line on stdin. Nothing else may be written
// there, so a stray write cannot be read as an answer to the next question.
function answer(child, text) {
  if (!child || child.killed || !child.stdin || !child.stdin.writable) return false;
  try {
    child.stdin.write(String(text).replace(/[\r\n]/g, '') + '\n');
    return true;
  } catch {
    return false;
  }
}

// Ctrl+C, to the whole group. ayis traps it, closes its step and exits 130.
function interrupt(child) {
  if (!child || child.killed) return false;
  // Windows has no process groups or SIGINT to send: taskkill /T walks the tree
  // (ayis, and the ssh and aws it started) and ends it. ayis cannot close its step
  // first there, so a Stop on Windows is abrupt.
  if (process.platform === 'win32') {
    try {
      const tk = spawn('taskkill', ['/pid', String(child.pid), '/T', '/F'], { stdio: 'ignore' });
      tk.on('error', () => {});
      return true;
    } catch { return false; }
  }
  const sendSig = sig => {
    try { process.kill(-child.pid, sig); return true; }
    catch { try { child.kill(sig); return true; } catch { return false; } }
  };
  const ok = sendSig('SIGINT');
  if (ok) {
    // Escalate if the child ignores SIGINT so orphans cannot survive quit.
    const tTerm = setTimeout(() => { if (child.exitCode === null && !child.signalCode) sendSig('SIGTERM'); }, 3000);
    const tKill = setTimeout(() => { if (child.exitCode === null && !child.signalCode) sendSig('SIGKILL'); }, 6000);
    tTerm.unref();
    tKill.unref();
    child.once('exit', () => { clearTimeout(tTerm); clearTimeout(tKill); });
  }
  return ok;
}

module.exports = { run, answer, interrupt, spawnArgs };
