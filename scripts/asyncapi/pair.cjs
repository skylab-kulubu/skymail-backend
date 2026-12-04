'use strict';
// Bu dosya skylab-kulubu/e-skylab@570c8a4 tools/asyncapi/contracts.cjs dosyasından uyarlanmıştır
// (iki yönlü denetim aynı: takesType, valid, checkWay; burada iki yerel belgenin birer işlemi).
//
// Consumer-driven contract check of one producer's send operation against one consumer's receive
// operation, both documents in this repository (SkyMail's backend and its Exchange worker; hub
// ticket 10). Both ways:
//   - every example the producer sends is taken by a consumer message of its CloudEvents type (its
//     headers and payload schemas, the same content mode);
//   - every example the consumer receives is valid against the producer's message of that type, so
//     a producer that narrows what it sends (an enum, a required field) is caught.
// Usage: node pair.cjs <producer.json>#<send operation> <consumer.json>#<receive operation>
const fs = require('node:fs');
const { Parser, DiagnosticSeverity } = require('@asyncapi/parser');
const Ajv = require('ajv');
const addFormats = require('ajv-formats');

const STRUCTURED = 'application/cloudevents+json';
const failures = [];
const structured = (contentType) => (contentType || '').toLowerCase().startsWith(STRUCTURED);

async function operationMessages(arg, action) {
  const [file, opId] = arg.split('#');
  if (!file || !opId) throw new Error(`${arg}: <file>#<operation>`);
  const { document, diagnostics } = await new Parser().parse(fs.readFileSync(file, 'utf8'));
  const errors = diagnostics.filter((d) => d.severity === DiagnosticSeverity.Error);
  if (!document || errors.length) throw new Error(`${file}: ${errors.map((e) => e.message).join('; ') || 'unparsable'}`);
  const op = document.operations().get(opId);
  if (!op) throw new Error(`${file} has no operation ${opId}`);
  if ((action === 'send') !== op.isSend()) throw new Error(`${file}#${opId} is not a ${action} operation`);
  return op.messages().all().map((m) => ({
    id: m.id() || m.name(),
    contentType: m.contentType() || document.defaultContentType(),
    headers: m.hasHeaders() ? m.headers().json() : null,
    payload: m.hasPayload() ? m.payload().json() : null,
    examples: m.examples().all().map((e) => ({ name: e.name(), headers: e.headers() || {}, payload: e.payload() })),
  }));
}

const exampleType = (m, ex) => (structured(m.contentType) ? (ex.payload || {}).type : ex.headers.cloudEvents_type);

function takesType(message, type) {
  const schema = structured(message.contentType)
    ? ((message.payload || {}).properties || {}).type
    : ((message.headers || {}).properties || {}).cloudEvents_type;
  if (!schema || typeof type !== 'string') return false;
  if ('const' in schema) return schema.const === type;
  if (Array.isArray(schema.enum)) return schema.enum.includes(type);
  if (schema.pattern) return new RegExp(schema.pattern).test(type);
  return false;
}

function valid(schema, value) {
  const ajv = new Ajv({ strict: false, allErrors: true, addUsedSchema: false });
  addFormats(ajv);
  const check = ajv.compile(schema);
  return check(value) ? null : ajv.errorsText(check.errors);
}

function checkWay(label, from, to, toName) {
  let n = 0;
  for (const m of from) {
    for (const ex of m.examples) {
      const where = `${label} ${m.id} example ${ex.name}`;
      const type = exampleType(m, ex);
      const candidates = to.filter((t) => takesType(t, type));
      if (candidates.length === 0) {
        failures.push(`${where}: no message of ${toName} takes type ${type}`);
        continue;
      }
      const problems = [];
      const ok = candidates.some((t) => {
        const why = [];
        if (structured(t.contentType) !== structured(m.contentType)) why.push(`content mode ${m.contentType} is not ${t.contentType}`);
        const p = t.payload && valid(t.payload, ex.payload);
        if (p) why.push(`payload against ${t.id}: ${p}`);
        const h = t.headers && valid(t.headers, ex.headers);
        if (h) why.push(`headers against ${t.id}: ${h}`);
        problems.push(...why);
        return why.length === 0;
      });
      if (!ok) failures.push(`${where}: ${problems.join('; ')}`);
      n++;
    }
  }
  return n;
}

(async () => {
  const [producerArg, consumerArg] = process.argv.slice(2);
  if (!producerArg || !consumerArg) {
    console.error('usage: node pair.cjs <producer.json>#<send operation> <consumer.json>#<receive operation>');
    process.exit(2);
  }
  const sends = await operationMessages(producerArg, 'send');
  const receives = await operationMessages(consumerArg, 'receive');
  const sent = checkWay(`${producerArg} ->`, sends, receives, consumerArg);
  const back = checkWay(`${consumerArg} <-`, receives, sends, producerArg);
  for (const f of failures) console.error(`ERROR ${f}`);
  if (failures.length) process.exit(1);
  console.log(`${producerArg} -> ${consumerArg}: ${sent} example(s) taken, ${back} example(s) sent as expected`);
})().catch((err) => {
  console.error(err.message || err);
  process.exit(1);
});
