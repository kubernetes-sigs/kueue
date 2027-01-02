#!/usr/bin/env node
/**
 * pr.mjs — extract the pull request title and body for RedReceipt's claim check.
 *
 *   pr.mjs claim OUT      write the pull request title and body to OUT, so the gate can
 *                         check the claim against the diff without any extra input.
 *
 * Best effort: a missing event file or empty description is a notice, not an error.
 * Adapted for Kueue from upstream cxi09l/redreceipt v0.2.1 (commit bfc12f8) with
 * the unused PR comment mode removed.
 */

import { readFile, writeFile } from 'node:fs/promises';

function notice(message) {
  console.log(`::notice::RedReceipt: ${message}`);
}

async function readEvent() {
  const eventPath = process.env.GITHUB_EVENT_PATH;
  if (!eventPath) return null;
  try {
    return JSON.parse(await readFile(eventPath, 'utf8'));
  } catch {
    return null;
  }
}

async function claim(outPath) {
  const event = await readEvent();
  const pr = event && event.pull_request;
  const text = pr ? `${pr.title || ''}\n\n${pr.body || ''}`.trim() : '';
  await writeFile(outPath, text + '\n');
  if (!text) notice('no pull request description found; the claim check is skipped for this run');
}

const [mode, target] = process.argv.slice(2);
if (mode === 'claim' && target) {
  await claim(target);
} else {
  console.error('usage: pr.mjs claim OUT');
  process.exit(2);
}
