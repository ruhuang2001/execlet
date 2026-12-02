import assert from 'node:assert/strict';
import { test } from 'node:test';
import { Client, SandboxError } from '@execlet/sdk';

const sid = 'sbx_one', eid = 'exe_retained';
const startPath = `/v1/sandboxes/${sid}/executions`;
const capsPath = '/v1/capabilities';
const run = { command: ['true'] };
const running = { id: eid, sandbox_id: sid, state: 'running' };
const terminal = { ...running, state: 'completed', termination_reason: 'exited', exit_code: 0 };
const conflict = { code: 'invalid_state', message: 'sandbox is killed' };

function fixture(route) {
  const calls = [];
  const client = new Client({ domain: 'http://sdk.test', fetch: async (url, init) => {
    const call = { method: init.method, path: new URL(url).pathname, headers: init.headers,
      body: init.body && JSON.parse(init.body), signal: init.signal };
    calls.push(call);
    return route(call);
  } });
  return { client, calls };
}

test('aborting before the first start fetch never starts or cancels work', async () => {
  for (const cancelRemote of [true, false]) {
    for (const when of ['already aborted', 'immediately after call', 'during capability discovery']) {
      const controller = new AbortController();
      const { client, calls } = fixture(({ path }) => {
        if (path === capsPath) {
          controller.abort();
          return Response.json({ capabilities: ['execution.env-cwd.v1'] });
        }
        return Response.json(path === startPath ? running : terminal);
      });
      const preflight = when === 'during capability discovery';
      if (when === 'already aborted') controller.abort();
      const pending = client.startExecution(sid, preflight ? { ...run, cwd: '/tmp' } : run,
        { signal: controller.signal, cancelRemote });
      if (when === 'immediately after call') {
        assert.equal(calls.length, 0);
        controller.abort();
      }
      await assert.rejects(pending, { name: 'SandboxError', code: 'canceled', execution: undefined });
      assert.deepEqual(calls.map(c => [c.method, c.path]), preflight ? [['GET', capsPath]] : [], when);
    }
  }
});

test('after a lost start reply, abort uses the same invocation and cancels exactly once', async () => {
  const controller = new AbortController();
  const { client, calls } = fixture(({ path }) => {
    if (calls.length === 1) {
      controller.abort();
      throw new TypeError('lost accepted start');
    }
    return Response.json(path === startPath ? running : terminal);
  });
  const pending = client.startExecution(sid, run, { signal: controller.signal });
  await assert.rejects(pending, error => {
    assert.equal(error.code, 'canceled');
    assert.deepEqual(error.execution, terminal);
    assert.equal(error.idempotencyKey, calls[0].body.idempotency_key);
    return true;
  });
  assert.deepEqual(calls.map(c => [c.method, c.path]), [
    ['POST', startPath], ['POST', startPath], ['POST', `${startPath}/${eid}/cancel`],
  ]);
  assert.deepEqual(calls[1].body, calls[0].body);
  assert.match(calls[0].body.idempotency_key, /^[a-f0-9]{32}$/);
  assert.notEqual(calls[1].signal, controller.signal);
});

test('abort during keyed retry backoff retains a known ID, even if recovery conflicts', async () => {
  for (const cancelRemote of [true, false]) {
    const controller = new AbortController();
    const { client, calls } = fixture(() => {
      if (calls.length !== 1) return Response.json(conflict, { status: 409 });
      setImmediate(() => controller.abort());
      return Response.json({ code: 'backend_error', message: 'start unconfirmed', execution_id: eid },
        { status: 502, headers: { 'Retry-After': '60' } });
    });
    await assert.rejects(client.startExecution(sid, run, { signal: controller.signal, cancelRemote }), error => {
      assert.equal(error.code, cancelRemote ? 'cancel_unconfirmed' : 'wait_timeout');
      assert.deepEqual(error.execution, { id: eid, sandbox_id: sid });
      assert.equal(error.idempotencyKey, calls[0].body.idempotency_key);
      if (cancelRemote) assert.equal(error.cause.statusCode, 502);
      return true;
    });
    assert.deepEqual(calls.map(c => [c.method, c.path, c.body]), Array(cancelRemote ? 2 : 1).fill(['POST', startPath, calls[0].body]));
  }
});

for (const [label, warning, suppliedKey] of [
  ['structured', { code: 'backend_error', message: 'start outcome unknown', execution_id: eid }, 'caller-key'],
  ['message only', { code: 'backend_error', message: `managed identity unconfirmed; retained execution ${eid}; do not start with a new key` }],
  ['plain text', { code: 'http_error', message: `start unconfirmed; sandbox retired; retained execution ${eid}` }, 'original'],
]) {
  test(`same-key 409 preserves the first identity-bearing 502 (${label})`, async () => {
    const replies = [label === 'plain text' ? new Response(warning.message, { status: 502 }) : Response.json(warning, { status: 502 })];
    if (!suppliedKey) replies.push(Response.json({ ...warning, execution_id: 'exe_later', message: 'later warning' }, { status: 502 }));
    replies.push(Response.json(conflict, { status: 409 }));
    const attempts = replies.length;
    const { client, calls } = fixture(() => replies.shift());
    await assert.rejects(client.startExecution(sid, { ...run, idempotency_key: suppliedKey }), error => {
      assert(error instanceof SandboxError);
      assert.equal(error.statusCode, 502);
      assert.equal(error.code, warning.code);
      assert.equal(error.message, warning.message);
      assert.deepEqual(error.execution, { id: eid, sandbox_id: sid });
      assert.equal(error.idempotencyKey, calls[0].body.idempotency_key);
      return true;
    });
    assert.deepEqual(calls.map(c => [c.method, c.path, c.body]), Array(attempts).fill(['POST', startPath, calls[0].body]));
    if (suppliedKey) assert.equal(calls[0].body.idempotency_key, suppliedKey);
    else assert.match(calls[0].body.idempotency_key, /^[a-f0-9]{32}$/);
  });
}

test('a successful same-key replay resolves; a later invocation does not inherit its 502', async () => {
  const warning = { code: 'backend_error', message: 'start unconfirmed', execution_id: eid };
  const replies = [Response.json(warning, { status: 502 }), Response.json(running), Response.json(conflict, { status: 409 })];
  const { client, calls } = fixture(() => replies.shift());
  assert.deepEqual(await client.startExecution(sid, run), running);
  await assert.rejects(client.startExecution(sid, run), { code: conflict.code, statusCode: 409, execution: undefined });
  assert.deepEqual(calls[1].body, calls[0].body);
  assert.notEqual(calls[2].body.idempotency_key, calls[0].body.idempotency_key);
});

test('an accepted start with a storage error cannot be replaced by another execution or refusal', async () => {
  const warning = { code: 'unavailable', message: 'accepted but could not persist identity', execution_id: eid };
  for (const replay of [Response.json({ ...running, id: 'another' }), Response.json(conflict, { status: 409 }), new Response('{"id":')]) {
    const replies = [Response.json(warning, { status: 503 }), replay];
    const { client, calls } = fixture(() => replies.shift());
    await assert.rejects(client.startExecution(sid, run), error => {
      assert.equal(error.statusCode, 503); assert.equal(error.message, warning.message);
      assert.deepEqual(error.execution, { id: eid, sandbox_id: sid });
      assert.equal(error.idempotencyKey, calls[0].body.idempotency_key);
      return true;
    });
    assert.deepEqual(calls[0].body, calls[1].body);
  }
});

test('a first 409 or ordinary gateway failure then 409 has no retained identity', async () => {
  for (const previous of [[], [Response.json({ code: 'backend_error', message: 'gateway failed' }, { status: 502 })]]) {
    const replies = [...previous, Response.json(conflict, { status: 409 })];
    const { client, calls } = fixture(() => replies.shift());
    await assert.rejects(client.startExecution(sid, run), error => {
      assert.equal(error.code, conflict.code); assert.equal(error.statusCode, 409);
      assert.equal(error.message, conflict.message); assert.equal(error.execution, undefined);
      assert.equal(error.idempotencyKey, calls[0].body.idempotency_key);
      return true;
    });
    assert.equal(calls.length, previous.length + 1);
  }
});

test('PTY gap is reported before its bytes; resuming from the retained byte offset yields them once', async () => {
  const stdout = (end, bytes, truncated) => `id: ${end}\nevent: stdout\ndata: ${JSON.stringify({
    data: Buffer.from(bytes).toString('base64'), truncated,
  })}\n\n`;
  const retained = [0, 0xff, 0x80, 10, 0x7f];
  const first = 2 ** 32 + 17, after = first + retained.length;
  const { client, calls } = fixture(({ path, headers }) => {
    if (path === capsPath) return Response.json({ capabilities: ['terminals.v1'] });
    assert.equal(path, `/v1/sandboxes/${sid}/terminals/term_one/events`);
    const resume = headers.get('Last-Event-ID') === String(first);
    return new Response((resume ? '' : stdout(21, [0, 1], false)) + stdout(after, retained, !resume) +
      stdout(after + 1, [3], false) + 'event: closed\ndata: {}\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
  });
  const bytes = [], iterator = client.streamTerminal(sid, 'term_one', { offset: 19 });
  let resumeOffset;
  await assert.rejects(async () => {
    for await (const chunk of iterator) bytes.push(...chunk);
  }, error => {
    assert(error instanceof SandboxError);
    assert.equal(error.code, 'terminal_gap');
    assert.equal(error.retryable, false);
    assert.equal(error.resumeOffset, first);
    resumeOffset = error.resumeOffset;
    return true;
  });
  assert.deepEqual(bytes, [0, 1]);
  assert.equal((await iterator.next()).done, true);
  for await (const chunk of client.streamTerminal(sid, 'term_one', { offset: resumeOffset })) {
    assert(chunk instanceof Uint8Array);
    bytes.push(...chunk);
  }
  assert.deepEqual(bytes, [0, 1, ...retained, 3]);
  assert.deepEqual(calls.filter(c => c.path !== capsPath).map(c => c.headers.get('Last-Event-ID')), ['19', String(first)]);
});
