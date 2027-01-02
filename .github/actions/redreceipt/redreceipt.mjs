#!/usr/bin/env node
/**
 * redreceipt — make a bug-fix pull request prove its own claim.
 *
 * For a change that claims a fix, run the tests it adds or changes twice:
 * once against the base commit (they must fail) and once against the head commit
 * (they must pass). A test that passes without the fix proves nothing, and the
 * receipt says so.
 *
 * Security: the pull request's code is untrusted. Runs are sandboxed (docker,
 * no network, memory/cpu/pid limits, read-only root, no secrets in the env) and
 * the gate's own config is read from the base commit, never from the pull request.
 */

import { execFileSync, spawn, spawnSync } from 'node:child_process';
import { mkdtemp, rm, writeFile, readFile, symlink, stat, readdir, mkdir } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const VERSION = '0.2.1';

const HELP = `redreceipt ${VERSION} — make a bug-fix pull request prove its own claim

  node redreceipt.mjs --test-cmd "npm test -- {tests}" [options]
  node redreceipt.mjs --stack go [options]
  node redreceipt.mjs init [--stack auto|node|python|go|rust] [--write]

Options
  --repo DIR             Repository to inspect (default: .)
  --base REF             Base ref (default: origin/main, main, origin/master, master, else HEAD~1)
  --head REF             Head ref (default: HEAD)
  --test-cmd CMD         Command that runs the tests. Placeholders: {tests} (changed test files),
                         {test-dirs} (directories holding them). Defaults to testCmd in .redreceipt.json
                         on the base commit, then to the --stack preset.
  --stack NAME           auto|node|python|go|rust. Supplies the image and a default test command;
                         auto detects the stack from the repository. Default: auto.
  --setup-cmd CMD        Command that installs dependencies, run once before the tests in each tree
                         (for example "npm ci" or "pip install -e ."). Defaults to setupCmd in the config.
  --claim FILE           File holding the pull request description, for the claim/diff check
  --tests GLOBS          Operator override for test file patterns (comma separated)
  --support GLOBS        Operator override for test fixture patterns (comma separated)
  --source GLOBS         Operator override for source file patterns (comma separated)
  --sandbox docker|none  Where the code runs (default: docker)
  --image IMAGE          Container image for the sandbox (or sandbox.image in the config)
  --network none|bridge  Network for the sandbox container (default: none; bridge only for dependency installs)
  --timeout SECONDS      Per-run timeout (default: 900, or sandbox.timeoutSeconds in the config)
  --allow-unsandboxed    Run without a sandbox. Local use only; never in CI.
  --json FILE            Write the machine-readable result
  --receipt FILE         Write the Markdown receipt
  --print-receipt        Print the receipt to stdout
  --quiet                Only print the verdict line
  --help                 Show this help

Exit codes: 0 verified · 1 not verified · 2 error or inconclusive`;

// ---------------------------------------------------------------------------
// Glob matching
// ---------------------------------------------------------------------------
// Minimal glob matcher: supports **, *, ? and literal segments. No dependencies.
export function globToRegExp(pattern) {
  let out = '';
  for (let i = 0; i < pattern.length; i += 1) {
    const char = pattern[i];
    if (char === '*') {
      if (pattern[i + 1] === '*') {
        i += 1;
        if (pattern[i + 1] === '/') { i += 1; out += '(?:.*/)?'; } else { out += '.*'; }
      } else {
        out += '[^/]*';
      }
    } else if (char === '?') {
      out += '[^/]';
    } else if ('\\^$.|+()[]{}'.includes(char)) {
      out += '\\' + char;
    } else {
      out += char;
    }
  }
  return new RegExp('^' + out + '$');
}

export function matchesAny(file, patterns = []) {
  const normalised = file.replace(/^\.\//, '');
  return patterns.some((pattern) => globToRegExp(pattern).test(normalised));
}

// ---------------------------------------------------------------------------
// Configuration (read from the base commit)
// ---------------------------------------------------------------------------
const CONFIG_PATH = '.redreceipt.json';

const DEFAULTS = {
  testCmd: null,
  setupCmd: null,
  tests: ['test/**', 'tests/**', '**/*.test.*', '**/*.spec.*', '**/*_test.go', '**/test_*.py',
    // Node projects often keep a single suite at the root instead of *.test.* files.
    '**/test.js', '**/test.mjs', '**/test.cjs', '**/test.ts'],
  support: ['fixtures/**', '**/fixtures/**', 'testdata/**', '**/testdata/**', '__fixtures__/**'],
  source: ['src/**', 'lib/**', 'app/**', 'pkg/**', 'cmd/**', '*.js', '*.mjs', '*.cjs', '*.ts', '*.tsx', '*.go', '*.py', '*.rs', '*.java', '*.rb', '*.php', '*.c', '*.cc', '*.h'],
  docs: ['docs/**', '*.md', '**/*.md', 'LICENSE', '.github/**'],
  requireTest: true,
  sandbox: { mode: 'docker', image: null, memory: '2g', cpus: '2', pidsLimit: 512, network: 'none', timeoutSeconds: 900 },
};

// ---------------------------------------------------------------------------
// Stacks
// ---------------------------------------------------------------------------
// A repo should not have to hand-write a test command to get its first receipt.
// Each preset is only a starting point: .redreceipt.json on the base branch, then
// --test-cmd, win over it, and both are operator-controlled.
export const STACKS = {
  node: { image: 'node:22', testCmd: 'npm test -- {tests}', markers: ['package.json'], needsDeps: true },
  python: { image: 'python:3.12', testCmd: 'python -m pytest -q {tests}', markers: ['pyproject.toml', 'setup.py', 'setup.cfg', 'tox.ini', 'pytest.ini', 'requirements.txt'], needsDeps: true },
  go: { image: 'golang:1.26', testCmd: 'go test -json {test-dirs}', markers: ['go.mod'], needsDeps: true },
  rust: { image: 'rust:1', testCmd: 'cargo test', markers: ['Cargo.toml'], needsDeps: true },
};

async function exists(target) {
  try { await stat(target); return true; } catch { return false; }
}

export async function detectStack(repoDir) {
  for (const [name, preset] of Object.entries(STACKS)) {
    for (const marker of preset.markers) {
      if (await exists(path.join(repoDir, marker))) return name;
    }
  }
  // No manifest: fall back to the test files that are actually there.
  for (const [name, pattern] of [['go', /\.go$/], ['python', /\.py$/], ['node', /\.(mjs|cjs|js|ts)$/], ['rust', /\.rs$/]]) {
    const found = await findFile(repoDir, pattern, 2);
    if (found) return name;
  }
  return null;
}

async function findFile(dir, pattern, depth) {
  if (depth < 0) return null;
  let entries;
  try { entries = await readdir(dir, { withFileTypes: true }); } catch { return null; }
  for (const entry of entries) {
    if (entry.name === '.git' || entry.name === 'node_modules') continue;
    if (entry.isFile() && pattern.test(entry.name)) return path.join(dir, entry.name);
  }
  for (const entry of entries) {
    if (entry.name === '.git' || entry.name === 'node_modules' || !entry.isDirectory()) continue;
    const found = await findFile(path.join(dir, entry.name), pattern, depth - 1);
    if (found) return found;
  }
  return null;
}

export async function resolveStack(name, repoDir) {
  const requested = name && name !== 'auto' ? name : await detectStack(repoDir);
  if (!requested) return { stack: null, image: null, testCmd: null };
  const preset = STACKS[requested];
  if (!preset) throw new Error(`unknown stack "${requested}": use auto, ${Object.keys(STACKS).join(', ')}`);
  return { stack: requested, image: preset.image, testCmd: preset.testCmd };
}

function merge(base, override) {
  const out = { ...base };
  for (const [key, value] of Object.entries(override || {})) {
    if (value && typeof value === 'object' && !Array.isArray(value) && base[key] && typeof base[key] === 'object' && !Array.isArray(base[key])) {
      out[key] = merge(base[key], value);
    } else {
      out[key] = value;
    }
  }
  return out;
}

// Config is read from the BASE commit only. A pull request cannot loosen its own gate.
export function loadConfig(repoDir, baseRef) {
  let raw = null;
  try {
    raw = execFileSync('git', ['-C', repoDir, 'show', `${baseRef}:${CONFIG_PATH}`], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] });
  } catch {
    raw = null;
  }
  if (!raw) return { config: merge(DEFAULTS, {}), source: 'defaults', raw: null };
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch (error) {
    throw new Error(`${CONFIG_PATH} on ${baseRef} is not valid JSON: ${error.message}`);
  }
  return { config: merge(DEFAULTS, parsed), source: `${baseRef}:${CONFIG_PATH}`, raw };
}

// True when the pull request itself changes the gate's config (it is ignored, and the run says so).
function headChangesConfig(changedFiles) {
  return changedFiles.some((file) => file.path === CONFIG_PATH);
}

// ---------------------------------------------------------------------------
// Git plumbing
// ---------------------------------------------------------------------------
function git(repoDir, args, options = {}) {
  return execFileSync('git', ['-C', repoDir, ...args], { encoding: 'utf8', maxBuffer: 64 * 1024 * 1024, ...options });
}

function revParse(repoDir, ref) {
  return git(repoDir, ['rev-parse', '--verify', `${ref}^{commit}`]).trim();
}

function mergeBase(repoDir, base, head) {
  return git(repoDir, ['merge-base', base, head]).trim();
}

const STATUS = { A: 'added', M: 'modified', D: 'deleted', R: 'renamed', C: 'copied', T: 'typechange' };

function changedFiles(repoDir, from, to) {
  const raw = git(repoDir, ['diff', '--name-status', '-M', from, to]);
  const files = [];
  for (const line of raw.split('\n')) {
    if (!line.trim()) continue;
    const parts = line.split('\t');
    const code = parts[0][0];
    if (code === 'R' || code === 'C') {
      files.push({ status: STATUS[code], path: parts[2], from: parts[1] });
    } else {
      files.push({ status: STATUS[code] || 'changed', path: parts[1] });
    }
  }
  return files;
}

function fileAt(repoDir, ref, path) {
  return git(repoDir, ['show', `${ref}:${path}`], { stdio: ['ignore', 'pipe', 'ignore'] });
}

function diffOf(repoDir, from, to, paths = []) {
  return git(repoDir, ['diff', '--unified=0', from, to, '--', ...paths]);
}

function addWorktree(repoDir, dir, ref) {
  git(repoDir, ['worktree', 'add', '--detach', '--quiet', dir, ref]);
}

function removeWorktree(repoDir, dir) {
  try { git(repoDir, ['worktree', 'remove', '--force', dir]); } catch { /* best effort */ }
}

function checkoutPathsFrom(repoDir, ref, paths) {
  if (!paths.length) return;
  git(repoDir, ['checkout', ref, '--', ...paths]);
}

// ---------------------------------------------------------------------------
// Running the code under test
// ---------------------------------------------------------------------------
// Environment handed to the code under test: no tokens, no credentials, nothing inherited
// beyond PATH. Anything the runner needs to keep is opt-in via extraEnv.
function cleanEnv(extra = {}) {
  const env = {
    PATH: process.env.PATH || '/usr/local/bin:/usr/bin:/bin',
    HOME: '/tmp',
    CI: 'true',
    LANG: 'C.UTF-8',
    TZ: 'UTC',
  };
  for (const [key, value] of Object.entries(extra)) env[key] = value;
  return env;
}

function dockerArgs({ image, workdir, command, sandbox, diskTmp, cidfile }) {
  const args = ['run', '--rm'];
  if (cidfile) args.push('--cidfile', cidfile);
  args.push('--network', sandbox.network || 'none');
  if (sandbox.memory) args.push('--memory', String(sandbox.memory));
  if (sandbox.cpus) args.push('--cpus', String(sandbox.cpus));
  if (sandbox.pidsLimit) args.push('--pids-limit', String(sandbox.pidsLimit));
  args.push('--read-only');
  // A fresh anonymous volume gives each Go run disk-backed scratch space for
  // cold builds. Docker removes the volume with the container.
  if (diskTmp) args.push('--mount', 'type=volume,destination=/tmp');
  else args.push('--tmpfs', '/tmp:rw,exec,nosuid,nodev,size=1g');
  args.push('-v', `${workdir}:/work`);
  args.push('-w', '/work');
  args.push('--user', sandbox.user || '65534:65534');
  args.push('-e', 'CI=true', '-e', 'HOME=/tmp', '-e', 'LANG=C.UTF-8');
  args.push(image);
  // Keep the toolchain PATH declared by the container image.
  args.push('sh', '-c', command);
  return args;
}

function hasDocker() {
  const probe = spawnSync('docker', ['--version'], { encoding: 'utf8' });
  return probe.status === 0;
}

async function runCommand({ command, cwd, timeoutSeconds, sandbox, image, network, allowUnsandboxed, stack, cidfile }) {
  const started = Date.now();
  let argv;
  let usedSandbox = 'none';
  if (sandbox === 'docker') {
    if (!image) throw new Error('sandbox "docker" needs an image (set sandbox.image in .redreceipt.json or pass --image)');
    argv = { cmd: 'docker', args: dockerArgs({ image, workdir: cwd, command,
      sandbox: sandboxOptions(image, timeoutSeconds, network), diskTmp: stack === 'go', cidfile }) };
    usedSandbox = 'docker';
  } else {
    if (!allowUnsandboxed) throw new Error('refusing to run pull-request code outside a sandbox: pass --sandbox docker, or --allow-unsandboxed to accept the risk locally');
    argv = { cmd: 'sh', args: ['-lc', command] };
  }
  const options = {
    cwd: usedSandbox === 'docker' ? process.cwd() : cwd,
    env: cleanEnv(),
    encoding: 'utf8',
    timeout: Math.max(1, timeoutSeconds) * 1000,
  };
  if (stack === 'go') {
    const result = await runGoCommand(argv, options);
    if (result.timedOut && cidfile) {
      // Killing the Docker client does not necessarily stop the container.
      const id = (await readFile(cidfile, 'utf8').catch(() => '')).trim();
      if (/^[a-f0-9]{64}$/.test(id)) {
        spawnSync(argv.cmd, ['rm', '-fv', id], { env: options.env, timeout: 15000 });
      }
    }
    return Object.assign(result, { durationMs: Date.now() - started, sandbox: usedSandbox });
  }
  const result = spawnSync(argv.cmd, argv.args, { ...options, maxBuffer: 32 * 1024 * 1024 });
  const timedOut = result.error && result.error.code === 'ETIMEDOUT';
  return {
    exitCode: timedOut ? 124 : (result.status === null ? 125 : result.status),
    timedOut: Boolean(timedOut),
    stdout: result.stdout || '',
    stderr: result.stderr || '',
    durationMs: Date.now() - started,
    sandbox: usedSandbox,
  };
}

const GO_LOG_TAIL = 64 * 1024;

function runGoCommand({ cmd, args }, { cwd, env, timeout }) {
  return new Promise((resolve) => {
    const child = spawn(cmd, args, { cwd, env, stdio: ['ignore', 'pipe', 'pipe'] });
    const evidence = collectGoTestEvidence();
    let stdout = '';
    let stderr = '';
    let stdoutBytes = 0;
    let pending = '';
    let discarding = false;
    let timedOut = false;
    const timer = setTimeout(() => {
      timedOut = true;
      child.kill('SIGKILL');
    }, timeout);

    child.stdout.setEncoding('utf8').on('data', (chunk) => {
      stdoutBytes += Buffer.byteLength(chunk);
      stdout = (stdout + chunk).slice(-GO_LOG_TAIL);
      const lines = chunk.split('\n');
      for (let i = 0; i < lines.length; i++) {
        if (!discarding) {
          if (pending.length + lines[i].length > GO_LOG_TAIL) {
            pending = '';
            discarding = true;
            evidence.invalidate('Go produced a test event that exceeded the line limit.');
          } else {
            pending += lines[i];
          }
        }
        if (i < lines.length - 1) {
          if (!discarding) evidence.add(pending);
          pending = '';
          discarding = false;
        }
      }
    });
    child.stderr.setEncoding('utf8').on('data', (chunk) => {
      stderr = (stderr + chunk).slice(-GO_LOG_TAIL);
    });
    child.on('error', (error) => {
      stderr = (stderr + error.message).slice(-GO_LOG_TAIL);
    });
    child.on('close', (code) => {
      clearTimeout(timer);
      if (pending) evidence.add(pending);
      const exitCode = timedOut ? 124 : (code === null || code < 0 ? 125 : code);
      const result = { exitCode, timedOut, stdout, stderr, stdoutBytes };
      Object.defineProperty(result, 'goEvidence', { value: evidence.finish(exitCode) });
      resolve(result);
    });
  });
}

function sandboxOptions(image, timeoutSeconds, network) {
  return { image, network: network || 'none', memory: '2g', cpus: '2', pidsLimit: 512, timeoutSeconds };
}

// A run that failed because it could not reach the network looks like every other red run.
// Say so in the receipt instead of leaving the operator to read the log.
const NETWORK_HINTS = /dial tcp|no such host|Temporary failure in name resolution|network is unreachable|ENOTFOUND|EAI_AGAIN|Could not resolve host|Could not find a version that satisfies|proxyconnect|Failed to establish a new connection/i;

export function looksNetworkBlocked(run) {
  if (!run) return false;
  const text = `${run.stdout || ''}\n${run.stderr || ''}`;
  return NETWORK_HINTS.test(text);
}

// ---------------------------------------------------------------------------
// Deterministic diff checks
// ---------------------------------------------------------------------------
// Two cheap, deterministic checks that run on the diff itself. Neither one guesses authorship:
// they only ask whether the change keeps its promise.

const SKIP_PATTERNS = [
  { re: /^\+\s*(it|test|describe|context)\.(skip|todo)\s*\(/m, code: 'test-skipped', message: 'the change adds a skipped test' },
  { re: /^\+\s*(xit|xdescribe|xtest)\s*\(/m, code: 'test-skipped', message: 'the change adds a disabled test' },
  { re: /^\+.*@pytest\.mark\.skip/m, code: 'test-skipped', message: 'the change adds a pytest skip marker' },
  { re: /^\+.*t\.Skip(\(|f\()/m, code: 'test-skipped', message: 'the change adds a Go skip' },
  { re: /^\+.*#\[ignore\]/m, code: 'test-skipped', message: 'the change adds a Rust ignore attribute' },
  { re: /^\+\s*(it|test|describe)\.only\s*\(/m, code: 'test-focused', message: 'the change adds a focused test, which silences the rest of the suite' },
];

const ASSERTION = /^-.*(\bassert\b|\bassertEqual|\bexpect\s*\(|\bshould\.|\bt\.(Error|Fatal|Fatalf)\b|\brequire\.\w+\()/;

export function inspectTestDiff(diffText) {
  const flags = [];
  for (const { re, code, message } of SKIP_PATTERNS) {
    if (re.test(diffText)) flags.push({ code, message });
  }
  const removedAssertions = diffText.split('\n').filter((line) => ASSERTION.test(line)).length;
  const addedAssertions = diffText.split('\n').filter((line) => line.startsWith('+') && !line.startsWith('+++')).filter((line) => /\b(assert|assertEqual|expect\s*\(|should\.|t\.(Error|Fatal|Fatalf)|require\.\w+\()/.test(line)).length;
  if (removedAssertions > addedAssertions && removedAssertions > 0) {
    flags.push({ code: 'assertions-removed', message: `the change removes ${removedAssertions} assertion line(s) and adds ${addedAssertions}` });
  }
  return flags;
}

const FIX_CLAIM = /\b(fix|fixes|fixed|fixing|resolve[sd]?|resolving|close[sd]?|closing|bug|regression|broken|crash(es|ed)?)\b/i;

export function inspectClaim(claimText, { sourceFiles, tests, docs }) {
  if (!claimText) return [];
  if (!FIX_CLAIM.test(claimText)) return [];
  if (sourceFiles.length > 0) return [];
  if (tests.length > 0 || docs.length > 0) {
    return [{ code: 'claim-mismatch', message: 'the description claims a fix, but no source file changed (docs or tests only)' }];
  }
  return [{ code: 'claim-mismatch', message: 'the description claims a fix, but the change touches no source file' }];
}

// ---------------------------------------------------------------------------
// The receipt
// ---------------------------------------------------------------------------
const MAX_LINE = 200;
const MAX_EVIDENCE_LINES = 12;

// Everything that came from the pull request is untrusted text: strip control characters and
// terminal escapes, cap line length, and escape markdown table separators.
export function sanitize(text, maxLines = MAX_EVIDENCE_LINES) {
  const plain = String(text || '')
    .replace(/\u001b\[[0-9;]*[A-Za-z]/g, '')
    .replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/g, '');
  const lines = plain.split('\n').map((line) => line.replace(/\s+$/, '')).filter((line) => line.length > 0);
  return lines.slice(-maxLines).map((line) => (line.length > MAX_LINE ? line.slice(0, MAX_LINE) + '…' : line));
}

const cell = (value) => String(value).replace(/\|/g, '\\|').replace(/\n/g, ' ');

const VERDICT_TITLE = {
  verified: 'Verified: the changed tests fail without the fix and pass with it',
  test_does_not_catch: 'Not verified: the changed tests pass without the fix, so they prove nothing',
  fix_broken: 'Not verified: the fix does not make its own test pass',
  no_test: 'Not verified: the change claims a fix but adds or changes no test',
  inconclusive: 'Inconclusive: the runs did not produce a usable red/green pair',
  skipped: 'Skipped: nothing in this change needs a fix receipt',
};

const GO_VERDICT_TITLE = {
  verified: 'Verified (package-level): at least one test in the affected Go packages fails without the fix and passes with it',
  test_does_not_catch: 'Not verified (package-level): no test in the affected Go packages failed without the fix',
};

function formatBaseFailures(tests) {
  if (!tests || !tests.length) return 'none';
  const shown = tests.slice(0, 10).join(', ');
  return tests.length > 10 ? `${shown} +${tests.length - 10} more` : shown;
}

function goFailureOutput(run, baseFailedTests) {
  const stdout = run && run.stdout ? run.stdout : '';
  if (!stdout) return '';
  const failedSet = new Set(baseFailedTests || []);
  const failedLines = [];
  const allLines = [];
  for (const line of stdout.split('\n')) {
    let event;
    try { event = JSON.parse(line); } catch { continue; }
    if (!event || event.Action !== 'output' || typeof event.Output !== 'string') continue;
    allLines.push(event.Output);
    if (event.Package && event.Test && failedSet.has(`${event.Package}: ${event.Test}`)) {
      failedLines.push(event.Output);
    }
  }
  if (failedLines.length) return failedLines.join('');
  if (allLines.length) return allLines.join('');
  return '';
}

export function renderReceipt(result) {
  const lines = [];
  lines.push('## RedReceipt check');
  lines.push('');
  const title = (result.stack === 'go' && GO_VERDICT_TITLE[result.verdict]) || VERDICT_TITLE[result.verdict] || result.verdict;
  lines.push(`**${title}**`);
  lines.push('');
  const proof = result.stack === 'go' && result.verdict === 'inconclusive' ? '' : proofLine(result);
  if (proof) {
    lines.push(proof);
    lines.push('');
  }
  lines.push('| Check | Result |');
  lines.push('| --- | --- |');
  lines.push(`| Base commit (without the fix) | ${cell(describeRun(result.baseRun, 'red expected'))} |`);
  lines.push(`| Head commit (with the fix) | ${cell(describeRun(result.headRun, 'green expected'))} |`);
  if (result.stack === 'go') {
    lines.push('| Verdict scope | package-level (all tests in affected Go packages) |');
    lines.push(`| Base failing tests | ${cell(formatBaseFailures(result.baseFailedTests))} |`);
  }
  lines.push(`| Tests changed | ${cell(result.tests.length ? result.tests.join(', ') : 'none')} |`);
  lines.push(`| Source changed | ${cell(result.sourceFiles.length ? result.sourceFiles.slice(0, 6).join(', ') + (result.sourceFiles.length > 6 ? ` +${result.sourceFiles.length - 6} more` : '') : 'none')} |`);
  lines.push(`| Gate config | ${cell(result.configSource)} |`);
  lines.push(`| Sandbox | ${cell(result.sandbox)} |`);
  lines.push('');
  if (result.flags.length) {
    lines.push('**Flags**');
    lines.push('');
    for (const flag of result.flags) lines.push(`- \`${flag.code}\` ${flag.message}`);
    lines.push('');
  }
  for (const [label, run] of [['Base run output (tail)', result.baseRun], ['Head run output (tail)', result.headRun]]) {
    if (!run) continue;
    const goOut = result.stack === 'go' ? goFailureOutput(run, result.baseFailedTests) : '';
    const evidence = sanitize(goOut || run.stderr || run.stdout);
    if (!evidence.length) continue;
    lines.push(`<details><summary>${label}</summary>`);
    lines.push('');
    lines.push('```');
    lines.push(...evidence);
    lines.push('```');
    lines.push('');
    lines.push('</details>');
    lines.push('');
  }
  lines.push(`<sub>redreceipt ${result.version} · ${result.generatedAt} · nothing here was authored by the pull request under test</sub>`);
  return lines.join('\n') + '\n';
}

// The one line a reviewer reads before anything else: red without the fix, green with it.
export function proofLine(result) {
  const base = result.baseRun;
  const head = result.headRun;
  if (!base || !head) return '';
  const mark = (run) => (run.exitCode === 0 ? '✅ pass' : run.timedOut ? '⏱ timeout' : '❌ fail');
  const seconds = (run) => `${(run.durationMs / 1000).toFixed(1)}s`;
  return `\`without the fix\` ${mark(base)} (exit ${base.exitCode}, ${seconds(base)}) → \`with the fix\` ${mark(head)} (exit ${head.exitCode}, ${seconds(head)})`;
}

function describeRun(run, expected) {
  if (!run) return `not run (${expected})`;
  if (run.timedOut) return `timed out after ${Math.round(run.durationMs / 1000)}s`;
  return `exit ${run.exitCode} in ${(run.durationMs / 1000).toFixed(1)}s`;
}

function parseArgs(argv) {
  const options = { repo: '.', sandbox: 'docker', printReceipt: false, quiet: false };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    const next = () => {
      const value = argv[++i];
      if (value === undefined) throw new Error(`${arg} needs a value`);
      return value;
    };
    if (arg === '--help' || arg === '-h') options.help = true;
    else if (arg === '--repo') options.repo = next();
    else if (arg === '--base') options.base = next();
    else if (arg === '--head') options.head = next();
    else if (arg === '--test-cmd') options.testCmd = next();
    else if (arg === '--claim') options.claim = next();
    else if (arg === '--setup-cmd') options.setupCmd = next();
    else if (arg === '--tests') options.tests = next().split(',').map((v) => v.trim()).filter(Boolean);
    else if (arg === '--support') options.support = next().split(',').map((v) => v.trim()).filter(Boolean);
    else if (arg === '--source') options.source = next().split(',').map((v) => v.trim()).filter(Boolean);
    else if (arg === '--sandbox') options.sandbox = next();
    else if (arg === '--stack') options.stack = next();
    else if (arg === '--network') options.network = next();
    else if (arg === '--image') options.image = next();
    else if (arg === '--timeout') options.timeout = Number(next());
    else if (arg === '--allow-unsandboxed') options.allowUnsandboxed = true;
    else if (arg === '--json') options.json = next();
    else if (arg === '--receipt') options.receipt = next();
    else if (arg === '--print-receipt') options.printReceipt = true;
    else if (arg === '--quiet') options.quiet = true;
    else if (arg.startsWith('--')) throw new Error(`Unknown option: ${arg}`);
    else throw new Error(`Unexpected argument: ${arg}`);
  }
  if (!['docker', 'none'].includes(options.sandbox)) throw new Error('--sandbox must be docker or none');
  if (options.network && !['none', 'bridge'].includes(options.network)) throw new Error('--network must be none or bridge');
  if (options.stack && !['auto', ...Object.keys(STACKS)].includes(options.stack)) throw new Error(`--stack must be auto, ${Object.keys(STACKS).join(', ')}`);
  return options;
}

function defaultBase(repoDir) {
  for (const ref of ['origin/main', 'main', 'origin/master', 'master']) {
    try { return revParse(repoDir, ref); } catch { /* try the next one */ }
  }
  return revParse(repoDir, 'HEAD~1');
}

function quoteList(paths) {
  return paths.map((file) => (/\s/.test(file) ? JSON.stringify(file) : file)).join(' ');
}

// {tests} is the changed test files, which pytest and node accept. Go takes packages,
// not files, so {test-dirs} expands to the directories that hold the changed tests.
export function expandCommand(template, tests) {
  const dirs = [...new Set(tests.map((file) => path.posix.dirname(file)))].map((dir) => (dir === '.' ? './' : `./${dir}`));
  let command = String(template);
  if (command.includes('{tests}')) command = command.replaceAll('{tests}', quoteList(tests));
  if (command.includes('{test-dirs}')) command = command.replaceAll('{test-dirs}', quoteList(dirs.length ? dirs : ['./']));
  return command;
}

export function classify(files, config) {
  const live = files.filter((file) => file.status !== 'deleted');
  return {
    tests: live.filter((file) => matchesAny(file.path, config.tests)).map((file) => file.path),
    support: live.filter((file) => !matchesAny(file.path, config.tests) && matchesAny(file.path, config.support)).map((file) => file.path),
    sourceFiles: live.filter((file) => matchesAny(file.path, config.source) && !matchesAny(file.path, config.tests)).map((file) => file.path),
    docs: live.filter((file) => matchesAny(file.path, config.docs) && !matchesAny(file.path, config.source)).map((file) => file.path),
    deletedTests: files.filter((file) => file.status === 'deleted' && matchesAny(file.path, config.tests)).map((file) => file.path),
  };
}

function collectGoTestEvidence() {
  const outcomes = new Map();
  const failedTestPackages = new Set();
  const packageOutcomes = new Map();
  let reason;
  function invalidate(message) {
    reason ||= message;
  }
  function add(line) {
    if (reason) return;
    let event;
    try { event = JSON.parse(line); } catch { return; }
    if (!event || typeof event !== 'object') return;

    if (event.Action === 'build-fail' || event.FailedBuild) {
      invalidate('Go could not build the tests.');
      return;
    }
    if (typeof event.Package !== 'string' || !['pass', 'fail', 'skip'].includes(event.Action)) return;
    if (outcomes.size + packageOutcomes.size >= 100_000 || event.Package.length > 1024 || event.Test?.length > 1024) {
      invalidate('Go reported more test result data than the gate can retain.');
      return;
    }
    if (!event.Test) {
      packageOutcomes.set(event.Package, event.Action);
      return;
    }
    if (typeof event.Test !== 'string') return;

    const key = JSON.stringify([event.Package, event.Test]);
    if (outcomes.has(key) && outcomes.get(key) !== event.Action) {
      invalidate('The same Go test reported conflicting outcomes.');
      return;
    }
    outcomes.set(key, event.Action);
    if (event.Action === 'fail') failedTestPackages.add(event.Package);
  }

  function finish(exitCode) {
    if (reason) return { reason };
    for (const [pkg, action] of packageOutcomes) {
      if (action === 'fail' && !failedTestPackages.has(pkg)) {
        return { reason: 'A Go package failed without a named test failure.' };
      }
    }
    if (exitCode !== (failedTestPackages.size ? 1 : 0) || !packageOutcomes.size) {
      return { reason: 'Go did not report a complete test result. Run the test command with go test -json.' };
    }
    return { outcomes };
  }
  return { add, finish, invalidate };
}

function goTestEvidence(run) {
  if (run.goEvidence) return run.goEvidence;
  const evidence = collectGoTestEvidence();
  for (const line of (run.stdout || '').split('\n')) evidence.add(line);
  return evidence.finish(run.exitCode);
}

export function goBaseFailures(run) {
  if (!run) return [];
  const base = goTestEvidence(run);
  if (!base || !base.outcomes) return [];
  return [...base.outcomes.entries()]
    .filter(([, action]) => action === 'fail')
    .map(([key]) => {
      const [pkg, test] = JSON.parse(key);
      return `${pkg}: ${test}`;
    })
    .sort();
}

export function decide({ tests, baseRun, headRun, sourceFiles = null, claimText = null, stack = null, flags = [] }) {
  if (!tests.length) {
    // Nothing to prove: a docs-only or test-only change is not a failed receipt, and neither is a
    // change whose description makes no fix claim. A required check must not go red on a typo fix.
    // claimText null means no description was supplied, so the gate cannot tell: keep it strict.
    if (sourceFiles !== null && sourceFiles.length === 0) return 'skipped';
    if (sourceFiles !== null && claimText !== null && !FIX_CLAIM.test(claimText)) return 'skipped';
    return 'no_test';
  }
  if (!baseRun || !headRun) return 'inconclusive';
  if (baseRun.timedOut || headRun.timedOut) return 'inconclusive';
  if (stack === 'go') {
    const base = goTestEvidence(baseRun);
    const head = goTestEvidence(headRun);
    if (base.reason || head.reason) {
      if (base.reason) flags.push({ code: 'go-base-inconclusive', message: base.reason });
      if (head.reason) flags.push({ code: 'go-head-inconclusive', message: head.reason });
      return 'inconclusive';
    }
    const baseFailures = [...base.outcomes.keys()].filter((test) => base.outcomes.get(test) === 'fail');
    const comparable = [...base.outcomes.keys()].some((test) =>
      base.outcomes.get(test) !== 'skip' && head.outcomes.has(test) && head.outcomes.get(test) !== 'skip');
    if (!comparable) return 'inconclusive';
    if (headRun.exitCode !== 0) return 'fix_broken';
    if (!baseFailures.length) return 'test_does_not_catch';
    return baseFailures.every((test) => head.outcomes.get(test) === 'pass') ? 'verified' : 'inconclusive';
  }
  const baseRed = baseRun.exitCode !== 0;
  const headGreen = headRun.exitCode === 0;
  if (baseRed && headGreen) return 'verified';
  if (!baseRed && headGreen) return 'test_does_not_catch';
  if (baseRed && !headGreen) return 'fix_broken';
  return 'inconclusive';
}

// Test runners need the repo's installed dependencies, which live outside git.
// Symlinking keeps the base run honest: it fails on the assertion, not on a missing module.
async function linkDependencies(repoDir, treeDir) {
  for (const name of ['node_modules', '.venv', 'vendor']) {
    const from = path.join(repoDir, name);
    const to = path.join(treeDir, name);
    try {
      await stat(from);
      await symlink(from, to, 'dir');
    } catch { /* absent, or already there */ }
  }
}


// ---------------------------------------------------------------------------
// init — write the one workflow file a repository needs
// ---------------------------------------------------------------------------
export function renderWorkflow({ stack, comment, testCmd }) {
  const lines = [];
  lines.push('# RedReceipt: a bug-fix pull request has to prove its claim.');
  lines.push('# It runs the tests the pull request adds or changes twice, without and with the fix:');
  lines.push('# red without the fix, green with it. Docs-only and non-fix changes are skipped.');
  lines.push('# https://github.com/cxi09l/redreceipt');
  lines.push('name: RedReceipt');
  lines.push('');
  lines.push('on:');
  lines.push('  pull_request:');
  lines.push('');
  lines.push('permissions:');
  lines.push('  contents: read');
  if (comment) lines.push('  pull-requests: write');
  lines.push('');
  lines.push('concurrency:');
  lines.push('  group: redreceipt-${{ github.event.pull_request.number }}');
  lines.push('  cancel-in-progress: true');
  lines.push('');
  lines.push('jobs:');
  lines.push('  redreceipt:');
  lines.push('    name: RedReceipt');
  lines.push('    runs-on: ubuntu-latest');
  lines.push('    steps:');
  lines.push('      - uses: actions/checkout@v4');
  lines.push('        with:');
  lines.push('          fetch-depth: 0');
  lines.push('      - uses: cxi09l/redreceipt@main');
  lines.push('        with:');
  if (stack) {
    lines.push(`          stack: ${stack}`);
    if (testCmd) lines.push(`          test-command: '${testCmd}'`);
  } else {
    lines.push('          # no stack detected: name the test command yourself');
    lines.push('          test-command: \'npm test -- {tests}\'');
  }
  if (comment) lines.push('          comment: true');
  lines.push('');
  return lines.join('\n');
}

// A Node repository whose package.json has no test script needs the runner named outright.
async function suggestedTestCommand(repoDir, preset) {
  if (preset.stack !== 'node') return null;
  try {
    const manifest = JSON.parse(await readFile(path.join(repoDir, 'package.json'), 'utf8'));
    if (manifest.scripts && manifest.scripts.test) return null;
  } catch { /* no manifest to read */ }
  return 'node --test {tests}';
}

function remoteSlug(repoDir) {
  try {
    const url = git(repoDir, ['remote', 'get-url', 'origin']).trim();
    const match = url.match(/github\.com[:/]+([^/]+)\/([^/.]+)/);
    return match ? `${match[1]}/${match[2]}` : null;
  } catch { return null; }
}

async function runInit(argv) {
  const options = { repo: '.', stack: 'auto', write: false, force: false, comment: false };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    const next = () => {
      const value = argv[++i];
      if (value === undefined) throw new Error(`${arg} needs a value`);
      return value;
    };
    if (arg === '--repo') options.repo = next();
    else if (arg === '--stack') options.stack = next();
    else if (arg === '--comment') options.comment = true;
    else if (arg === '--write') options.write = true;
    else if (arg === '--force') options.force = true;
    else if (arg === '--help' || arg === '-h') { console.log(HELP); return; }
    else throw new Error(`Unknown option for init: ${arg}`);
  }
  const repoDir = path.resolve(options.repo);
  const preset = await resolveStack(options.stack, repoDir);
  const testCmd = await suggestedTestCommand(repoDir, preset);
  const workflow = renderWorkflow({ stack: preset.stack, comment: options.comment, testCmd });
  const target = path.join(repoDir, '.github', 'workflows', 'redreceipt.yml');
  const slug = remoteSlug(repoDir);
  if (!options.write) {
    process.stdout.write(workflow);
    if (!preset.stack) console.error('# no stack detected: set test-command in the workflow by hand');
    return;
  }
  if (await exists(target) && !options.force) {
    throw new Error(`${target} already exists; pass --force to replace it`);
  }
  await mkdir(path.dirname(target), { recursive: true });
  await writeFile(target, workflow);
  console.log(`wrote ${path.relative(process.cwd(), target)}${preset.stack ? ` (stack: ${preset.stack})` : ' (no stack detected: set test-command)'}`);
  console.log('');
  console.log('Next:');
  console.log('  1. commit it and open a bug-fix pull request that adds a test');
  console.log('  2. the check runs on its own; read the job summary for the receipt');
  console.log('  3. when you trust it, require the RedReceipt check on the branch');
  if (slug) {
    console.log('');
    console.log('Badge for your README:');
    console.log(`  [![RedReceipt](https://github.com/${slug}/actions/workflows/redreceipt.yml/badge.svg)](https://github.com/${slug}/actions/workflows/redreceipt.yml)`);
  }
}

async function main() {
  const options = parseArgs(process.argv.slice(2));
  if (options.help) { console.log(HELP); process.exit(0); }
  const repoDir = path.resolve(options.repo);
  const baseRef = options.base ? revParse(repoDir, options.base) : defaultBase(repoDir);
  const headRef = revParse(repoDir, options.head || 'HEAD');
  const base = mergeBase(repoDir, baseRef, headRef);
  const files = changedFiles(repoDir, base, headRef);
  const loaded = loadConfig(repoDir, baseRef);
  const config = loaded.config;
  // Operator-supplied overrides come from the workflow file, never from the pull request.
  if (options.tests) config.tests = options.tests;
  if (options.support) config.support = options.support;
  if (options.source) config.source = options.source;
  const configSource = loaded.source + (options.tests || options.support || options.source ? ' + operator overrides' : '');
  const classified = classify(files, config);
  const claimText = options.claim ? await readFile(options.claim, 'utf8') : '';
  const flags = [];
  if (headChangesConfig(files)) {
    flags.push({ code: 'config-from-pr', message: `${CONFIG_PATH} is changed by this pull request; it was ignored and the base version was used` });
  }
  if (classified.deletedTests.length) {
    flags.push({ code: 'test-removed', message: `the change deletes ${classified.deletedTests.length} test file(s): ${classified.deletedTests.slice(0, 4).join(', ')}` });
  }
  if (classified.tests.length) {
    const testDiff = diffOf(repoDir, base, headRef, classified.tests);
    flags.push(...inspectTestDiff(testDiff));
  }
  flags.push(...inspectClaim(claimText, classified));

  const preset = await resolveStack(options.stack || 'auto', repoDir);
  const testCmd = options.testCmd || config.testCmd || preset.testCmd;
  const setupCmd = options.setupCmd || config.setupCmd || '';
  const sandbox = options.sandbox;
  const image = options.image || config.sandbox.image || preset.image;
  const network = options.network || config.sandbox.network || 'none';
  const timeoutSeconds = options.timeout || config.sandbox.timeoutSeconds || 900;

  const result = {
    tool: 'redreceipt',
    version: VERSION,
    generatedAt: new Date().toISOString(),
    base: { ref: options.base || baseRef, commit: base },
    head: { ref: options.head || 'HEAD', commit: headRef },
    tests: classified.tests,
    support: classified.support,
    sourceFiles: classified.sourceFiles,
    docs: classified.docs,
    flags,
    configSource,
    stack: preset.stack,
    sandbox: sandbox === 'docker' ? `docker ${image || '(no image)'} (network ${network})` : 'none (unsandboxed)',
    command: testCmd,
    setup: setupCmd || null,
    baseRun: null,
    headRun: null,
    baseFailedTests: [],
    verdict: 'inconclusive',
  };

  if (!testCmd) throw new Error(`no test command: pass --test-cmd, or set testCmd in ${CONFIG_PATH} on the base commit`);
  if (sandbox === 'docker' && !hasDocker()) {
    throw new Error('docker is not available; refusing to run pull-request code unsandboxed (pass --sandbox none --allow-unsandboxed only for local experiments)');
  }

  const scratch = await mkdtemp(path.join(tmpdir(), 'redreceipt-'));
  const baseTree = path.join(scratch, 'base');
  const headTree = path.join(scratch, 'head');
  try {
    if (classified.tests.length) {
      addWorktree(repoDir, baseTree, base);
      addWorktree(repoDir, headTree, headRef);
      // The base tree gets the pull request's tests and test fixtures, but none of its source:
      // that is what "without the fix" means.
      checkoutPathsFrom(baseTree, headRef, [...classified.tests, ...classified.support]);
      await linkDependencies(repoDir, baseTree);
      await linkDependencies(repoDir, headTree);
      const command = expandCommand(testCmd, classified.tests);
      const setup = setupCmd ? expandCommand(setupCmd, classified.tests) : '';
      const full = setup ? `${setup} && ${command}` : command;
      const diskRun = sandbox === 'docker' && preset.stack === 'go';
      const runOptions = { command: full, timeoutSeconds, sandbox, image, network,
        allowUnsandboxed: options.allowUnsandboxed, stack: preset.stack };
      result.baseRun = await runCommand({ ...runOptions, cwd: baseTree, cidfile: diskRun ? path.join(scratch, 'base.cid') : undefined });
      result.headRun = await runCommand({ ...runOptions, cwd: headTree, cidfile: diskRun ? path.join(scratch, 'head.cid') : undefined });
      if (preset.stack === 'go') {
        result.baseFailedTests = goBaseFailures(result.baseRun);
      }
    }
    result.verdict = decide({
      tests: classified.tests,
      baseRun: result.baseRun,
      headRun: result.headRun,
      sourceFiles: classified.sourceFiles,
      claimText: options.claim ? claimText : null,
      stack: preset.stack,
      flags,
    });
  } finally {
    removeWorktree(repoDir, baseTree);
    removeWorktree(repoDir, headTree);
    await rm(scratch, { recursive: true, force: true });
  }

  if (network === 'none' && (looksNetworkBlocked(result.baseRun) || looksNetworkBlocked(result.headRun))) {
    flags.push({ code: 'network-blocked', message: 'a run could not reach the network, so dependencies could not be installed; set network: bridge (the container is still sandboxed)' });
  }

  const receipt = renderReceipt(result);
  if (options.json) await writeFile(options.json, JSON.stringify(result, null, 2) + '\n');
  if (options.receipt) await writeFile(options.receipt, receipt);
  if (options.printReceipt) console.log(receipt);
  if (!options.printReceipt) {
    console.log(`redreceipt: ${result.verdict}${result.stack ? ` (${result.stack})` : ''}`);
    if (!options.quiet) {
      console.log(`  base ${result.base.commit.slice(0, 10)} → ${result.baseRun ? `exit ${result.baseRun.exitCode}` : 'not run'}`);
      console.log(`  head ${result.head.commit.slice(0, 10)} → ${result.headRun ? `exit ${result.headRun.exitCode}` : 'not run'}`);
      for (const flag of flags) console.log(`  flag ${flag.code}: ${flag.message}`);
    }
  }
  if (result.verdict === 'verified' || result.verdict === 'skipped') process.exit(0);
  if (result.verdict === 'inconclusive') process.exit(2);
  process.exit(1);
}

const invokedDirectly = process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href;
if (invokedDirectly && process.argv[2] === 'init') {
  runInit(process.argv.slice(3)).catch((error) => {
    console.error(`redreceipt init: ${error.message}`);
    process.exit(2);
  });
} else if (invokedDirectly) {
  main().catch((error) => {
    console.error(`redreceipt: ${error.message}`);
    process.exit(2);
  });
}
