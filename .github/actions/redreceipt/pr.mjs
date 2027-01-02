#!/usr/bin/env node
/**
 * pr.mjs — the two places RedReceipt talks to the pull request instead of the log.
 *
 *   pr.mjs claim OUT      write the pull request title and body to OUT, so the gate can
 *                         check the claim against the diff without any extra input.
 *   pr.mjs comment FILE   post the Markdown receipt as a pull request comment, updating the
 *                         previous one instead of piling up a new comment on every push.
 *
 * Both are best effort: a missing token, a fork's read-only token or a plain push must never
 * turn a receipt into a second failure. Anything that goes wrong is a notice, not an error.
 */

import { readFile, writeFile } from 'node:fs/promises';

const MARKER = '<!-- redreceipt:receipt -->';
const API = 'https://api.github.com';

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

async function comment(receiptPath) {
  const token = process.env.GITHUB_TOKEN;
  const slug = process.env.GITHUB_REPOSITORY;
  if (!token) return notice('no token available, so the receipt was not posted as a comment');
  if (!slug) return notice('GITHUB_REPOSITORY is not set, so the receipt was not posted as a comment');
  const event = await readEvent();
  const number = event && ((event.pull_request && event.pull_request.number) || (event.issue && event.issue.number));
  if (!number) return notice('this run is not attached to a pull request, so nothing was posted');
  let receipt = '';
  try {
    receipt = await readFile(receiptPath, 'utf8');
  } catch {
    return notice('no receipt file was written, so nothing was posted');
  }
  const body = `${MARKER}\n${receipt}`;
  const headers = {
    authorization: `Bearer ${token}`,
    accept: 'application/vnd.github+json',
    'content-type': 'application/json',
    'user-agent': 'redreceipt',
  };
  try {
    const list = await fetch(`${API}/repos/${slug}/issues/${number}/comments?per_page=100`, { headers });
    if (!list.ok) return notice(`could not read the comments (HTTP ${list.status}); give the workflow permissions: pull-requests: write`);
    const existing = (await list.json()).find((item) => (item.body || '').includes(MARKER));
    const response = existing
      ? await fetch(`${API}/repos/${slug}/issues/comments/${existing.id}`, { method: 'PATCH', headers, body: JSON.stringify({ body }) })
      : await fetch(`${API}/repos/${slug}/issues/${number}/comments`, { method: 'POST', headers, body: JSON.stringify({ body }) });
    if (!response.ok) return notice(`could not post the receipt (HTTP ${response.status}); give the workflow permissions: pull-requests: write`);
    console.log(`RedReceipt: receipt ${existing ? 'updated' : 'posted'} on #${number}`);
  } catch (error) {
    notice(`could not reach the API: ${error.message}`);
  }
}

const [mode, target] = process.argv.slice(2);
if (mode === 'claim' && target) {
  await claim(target);
} else if (mode === 'comment' && target) {
  await comment(target);
} else {
  console.error('usage: pr.mjs claim OUT | pr.mjs comment RECEIPT');
  process.exit(2);
}
