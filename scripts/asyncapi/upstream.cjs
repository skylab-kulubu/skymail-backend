'use strict';
// The producers' AsyncAPI documents SkyMail keeps a copy of (contracts/producers.json; core-backend's
// scripts/asyncapi/upstream.cjs as it is): each copy's
// SHA-256 is the one the manifest pins, checked offline (ADR-0071, 2026-12-04 addendum:
// consumer-driven contract). Whether a producer's main still has that file is e-skylab's nightly
// check (tools/asyncapi/contracts.cjs --nightly), which reads this manifest.
// Usage: node upstream.cjs <contracts/producers.json>
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const manifest = process.argv[2];
if (!manifest) {
  console.error('usage: node upstream.cjs <producers.json>');
  process.exit(2);
}
const dir = path.dirname(manifest);
const { producers } = JSON.parse(fs.readFileSync(manifest, 'utf8'));
let failed = false;
for (const p of producers) {
  const sum = crypto.createHash('sha256').update(fs.readFileSync(path.join(dir, p.file))).digest('hex');
  if (!/^[0-9a-f]{64}$/.test(p.sha256 || '') || sum !== p.sha256) {
    console.error(`ERROR ${p.file}: SHA-256 ${sum} is not the pinned ${p.sha256} (${p.repo}:${p.path})`);
    failed = true;
  } else {
    console.log(`${p.file} = ${p.repo}:${p.path} sha256 ${sum.slice(0, 12)}`);
  }
}
if (failed) process.exit(1);
