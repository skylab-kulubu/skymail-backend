'use strict';
// Checks AsyncAPI 3 event contracts (ADR-0071, 2026-12-04 addendum):
//   1. the document, with the AsyncAPI parser's own rules (an error fails, a warning is printed);
//   2. every message has an example, and every example is valid against its message's headers and
//      payload schemas (the AsyncAPI 3 ruleset does not check examples);
//   3. every example is a CloudEvent by the platform's rule: specversion 1.0, a non-empty id, an
//      absolute source URI, a reverse-DNS type under com.yildizskylab., an RFC 3339 time, a
//      dataschema URI; for a message the document sends (in a send operation and in no receive
//      one), equal to the $id of the data's JSON Schema, while a receive schema carries no $id (the
//      $id is the producer's); in binary mode every attribute header under 256 bytes (RabbitMQ
//      hands a longer AMQP 0-9-1 string to an AMQP 1.0 consumer as binary); structured mode (content type
//      application/cloudevents+json, the attributes in the payload, the data schema the payload's
//      "data" property) or binary mode (the attributes in cloudEvents_* headers, the payload is the
//      data and its schema the data schema).
// Usage: node check.cjs <asyncapi.json>...
const fs = require('node:fs');
const path = require('node:path');
const { Parser, DiagnosticSeverity } = require('@asyncapi/parser');
const Ajv = require('ajv');
const addFormats = require('ajv-formats');

const TYPE_PREFIX = 'com.yildizskylab.';
const STRUCTURED = 'application/cloudevents+json';
const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$/;

function absoluteUri(value) {
  try {
    return typeof value === 'string' && new URL(value).protocol.length > 1;
  } catch {
    return false;
  }
}

// The attributes of an example: from the payload in structured mode, from the headers in binary mode.
function attributes(contentType, example) {
  if ((contentType || '').toLowerCase().startsWith(STRUCTURED)) {
    return { mode: 'structured', get: (name) => (example.payload || {})[name] };
  }
  return { mode: 'binary', get: (name) => (example.headers || {})['cloudEvents_' + name] };
}

// The JSON Schema of the event's data: the payload's "data" property in structured mode, the
// payload itself in binary mode.
function dataSchemaOf(contentType, payloadSchema) {
  if (!payloadSchema) return null;
  if ((contentType || '').toLowerCase().startsWith(STRUCTURED)) {
    return (payloadSchema.properties || {}).data || null;
  }
  return payloadSchema;
}

function cloudEventProblems(contentType, example, payloadSchema, sent) {
  const ce = attributes(contentType, example);
  const problems = [];
  if (ce.get('specversion') !== '1.0') problems.push(`${ce.mode}: specversion is not 1.0`);
  const id = ce.get('id');
  if (typeof id !== 'string' || id.length === 0 || id.length > 255) problems.push(`${ce.mode}: id is missing or longer than 255`);
  if (!absoluteUri(ce.get('source'))) problems.push(`${ce.mode}: source is not an absolute URI`);
  const type = ce.get('type');
  if (typeof type !== 'string' || !type.startsWith(TYPE_PREFIX)) problems.push(`${ce.mode}: type is not reverse-DNS under ${TYPE_PREFIX}`);
  if (!RFC3339.test(String(ce.get('time')))) problems.push(`${ce.mode}: time is not RFC 3339`);
  if (!absoluteUri(ce.get('dataschema'))) problems.push(`${ce.mode}: dataschema is not a URI`);
  const schema = dataSchemaOf(contentType, payloadSchema);
  if (sent && (!schema || schema.$id !== ce.get('dataschema'))) {
    problems.push(`${ce.mode}: dataschema ${ce.get('dataschema')} is not the $id of the data's schema (${schema && schema.$id})`);
  }
  if (!sent && schema && schema.$id) {
    problems.push(`${ce.mode}: a receive schema carries the $id ${schema.$id} (the producer's schema has it)`);
  }
  if (ce.mode === 'binary') {
    for (const [name, value] of Object.entries(example.headers || {})) {
      if (name.startsWith('cloudEvents_') && Buffer.byteLength(String(value), 'utf8') >= 256) {
        problems.push(`binary: header ${name} is 256 bytes or longer (an AMQP 1.0 consumer would get binary)`);
      }
    }
  }
  if (ce.mode === 'binary' && (contentType || '').toLowerCase().split(';')[0].trim() !== 'application/json') {
    problems.push('binary: the content type (datacontenttype) is not application/json');
  }
  return problems;
}

// A schema the parser handed back, without its own annotations; a fresh validator each time, so a
// schema's $id can repeat across messages.
function validator(schema) {
  const ajv = new Ajv({ strict: false, allErrors: true, addUsedSchema: false, validateSchema: true });
  addFormats(ajv);
  return ajv.compile(schema);
}

async function check(file) {
  const failures = [];
  const text = fs.readFileSync(file, 'utf8');
  const parser = new Parser();
  const { document, diagnostics } = await parser.parse(text, { source: path.resolve(file) });
  for (const d of diagnostics) {
    const where = d.path && d.path.length ? ' at ' + d.path.join('.') : '';
    if (d.severity === DiagnosticSeverity.Error) failures.push(`${d.code}: ${d.message}${where}`);
    else if (d.severity === DiagnosticSeverity.Warning) console.log(`  warning ${d.code}: ${d.message}${where}`);
  }
  if (!document) return failures.concat('the document could not be parsed');

  const messages = document.allMessages().all();
  // A message the document sends: in a send operation and in no receive one (core's delayed
  // retries send the messages it receives; those stay receive messages).
  const idsOf = (ops) => new Set(ops.flatMap((op) => op.messages().all().map((m) => m.id())));
  const sends = idsOf(document.operations().filterBySend());
  const receives = idsOf(document.operations().filterByReceive());
  if (messages.length === 0) failures.push('the document has no messages');
  for (const message of messages) {
    const name = message.id() || message.name();
    const examples = message.examples().all();
    if (examples.length === 0) failures.push(`${name}: no example`);
    const payloadSchema = message.hasPayload() ? message.payload().json() : null;
    const payload = payloadSchema ? validator(payloadSchema) : null;
    const headers = message.hasHeaders() ? validator(message.headers().json()) : null;
    const contentType = message.contentType() || document.defaultContentType();
    for (const example of examples) {
      const label = `${name} example ${example.name() || '?'}`;
      const json = { payload: example.payload(), headers: example.headers() };
      if (payload && !payload(json.payload)) failures.push(`${label}: payload ${new Ajv().errorsText(payload.errors)}`);
      if (headers && !headers(json.headers || {})) failures.push(`${label}: headers ${new Ajv().errorsText(headers.errors)}`);
      const sent = sends.has(message.id()) && !receives.has(message.id());
      for (const problem of cloudEventProblems(contentType, json, payloadSchema, sent)) failures.push(`${label}: ${problem}`);
    }
  }
  console.log(`  ${messages.length} message(s), ${messages.reduce((n, m) => n + m.examples().all().length, 0)} example(s)`);
  return failures;
}

(async () => {
  const files = process.argv.slice(2);
  if (files.length === 0) {
    console.error('usage: node check.cjs <asyncapi.json>...');
    process.exit(2);
  }
  let failed = false;
  for (const file of files) {
    console.log(file);
    const failures = await check(file);
    for (const f of failures) console.error(`  ERROR ${f}`);
    if (failures.length) failed = true;
  }
  if (failed) process.exit(1);
  console.log('asyncapi: every document, example and CloudEvent is valid');
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
