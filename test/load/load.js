// How storelet does under load, with k6 (https://k6.io):
//
//   k6 run -e URL=http://localhost:8080 -e KEY=stl_… -e BUCKET=receipts test/load/load.js
//
// The key needs read, write and delete on the bucket, which must take PDFs of
// SIZE bytes. Everything it stores goes under load/, and is deleted at the end
// of each round. VUS and DURATION change how hard and how long.
import http from 'k6/http';
import { check, fail } from 'k6';
import { Trend } from 'k6/metrics';

const { URL, KEY, BUCKET } = __ENV;
const SIZE = Number(__ENV.SIZE || 256 * 1024);

const put = new Trend('storelet_put', true);
const get = new Trend('storelet_get', true);
const head = new Trend('storelet_head', true);
const signed = new Trend('storelet_signed_upload', true);
const link = new Trend('storelet_follow_link', true);

export const options = {
  vus: Number(__ENV.VUS || 20),
  duration: __ENV.DURATION || '30s',
  thresholds: {
    checks: ['rate==1'], // one wrong answer or wrong byte count fails the run
  },
};

const file = '%PDF-1.7\n' + 'x'.repeat(SIZE - 9);
const auth = { Authorization: `Bearer ${KEY}` };
const objects = `${URL}/v1/buckets/${BUCKET}/objects`;

export function setup() {
  if (!URL || !KEY || !BUCKET) fail('set URL, KEY and BUCKET');
}

function timed(trend, res, status, more) {
  trend.add(res.timings.duration);
  const ok = check(res, { [`${res.request.method} answers ${status}`]: (r) => r.status === status, ...more });
  if (!ok) console.error(`${res.request.method} ${res.status} ${String(res.body).slice(0, 200)}`);
  return res;
}

const whole = { 'every byte came back': (r) => r.body.byteLength === SIZE };

export default function () {
  const key = `load/${__VU}/${__ITER}.pdf`;
  const address = `${objects}/${key}`;
  const json = { headers: { ...auth, 'Content-Type': 'application/json' } };

  timed(put, http.put(address, file, { headers: { ...auth, 'Content-Type': 'application/pdf' } }), 200);
  timed(head, http.head(address, { headers: auth }), 200);
  timed(get, http.get(address, { headers: auth, responseType: 'binary' }), 200, whole);

  const made = http.post(`${URL}/v1/buckets/${BUCKET}/links`, JSON.stringify({ key }), json);
  check(made, { 'a link is made': (r) => r.status === 201 });
  timed(link, http.get(made.json('url'), { responseType: 'binary' }), 200, whole);

  const start = http.post(`${URL}/v1/buckets/${BUCKET}/uploads`, JSON.stringify({ key: `${key}-signed.pdf`, content_type: 'application/pdf', size: SIZE }), json);
  if (check(start, { 'an upload is started': (r) => r.status === 201 })) {
    const { request, ticket } = start.json();
    if (request.method === 'PUT') { // Cloudinary's are forms, which this leaves out
      signed.add(http.request('PUT', request.url, file, { headers: request.headers }).timings.duration);
      check(http.post(`${URL}/v1/uploads/complete`, JSON.stringify({ ticket }), json), { 'an upload is completed': (r) => r.status === 200 });
    }
  }
  for (const gone of [address, `${address}-signed.pdf`]) {
    check(http.del(gone, null, { headers: auth }), { 'a file is deleted': (r) => r.status === 204 });
  }
}
