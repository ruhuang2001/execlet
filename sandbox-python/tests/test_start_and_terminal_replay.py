import base64
import unittest
from unittest.mock import patch

from execlet import CancellationToken, Client, Error, ExecuteRequest
from test_background_commands import BASE, SID, START, HTTPFixture, Reply, execution, frame


CONFLICT = Reply({"code": "invalid_state", "message": "sandbox is killed"}, 409)


class ReplayTests(unittest.TestCase):
    def setUp(self):
        self.http = HTTPFixture()
        self.addCleanup(self.http.close)
        self.client = Client(domain=self.http.domain, api_key="unit-key")
        self.addCleanup(self.client.close)

    def test_start_keeps_first_identified_502_on_conflict(self):
        generic = Reply({"code": "backend_error", "message": "gateway unavailable"}, 502)
        later = Reply({"code": "backend_error", "message": "retained execution exe_second"}, 502)
        for key, fields, warning, before, after in (
            ("", {"execution_id": "exe_first"}, "start unconfirmed; work may have run", (), ()),
            ("caller-key", {}, "start unconfirmed; sandbox retired; retained execution exe_first; cleanup unconfirmed",
             (generic,), (later,)),
        ):
            with self.subTest(key=key):
                self.http.records.clear()
                replies = (*before, Reply({"code": "backend_error", "message": warning, **fields}, 502), *after, CONFLICT)
                self.http.put("POST", START, *replies)
                with self.assertRaises(Error) as caught:
                    self.client.start_execution(SID, ExecuteRequest(command=["true"], idempotency_key=key))
                error = caught.exception
                self.assertEqual((error.status_code, error.code, error.message), (502, "backend_error", warning))
                self.assertEqual((error.execution.sandbox_id, error.execution.id), (SID, "exe_first"))
                starts = [r["body"] for r in self.http.requests("POST", START)]
                actual_key = starts[0]["idempotency_key"]
                self.assertTrue(actual_key)
                self.assertEqual(error.idempotency_key, actual_key)
                if key:
                    self.assertEqual(actual_key, key)
                self.assertEqual(starts, [{"command": ["true"], "idempotency_key": actual_key}] * len(replies))

    def test_conflict_without_retained_start_stays_conflict(self):
        for replies in ((CONFLICT,), (Reply({"code": "backend_error", "message": "proxy failure"}, 502), CONFLICT)):
            with self.subTest(attempts=len(replies)):
                self.http.records.clear()
                self.http.put("POST", START, *replies)
                with self.assertRaises(Error) as caught:
                    self.client.start_execution(SID, ExecuteRequest(command=["true"]))
                error = caught.exception
                self.assertEqual((error.status_code, error.code, error.message), (409, "invalid_state", "sandbox is killed"))
                self.assertIsNone(error.execution)
                self.assertIsNone(error.resume_offset)
                keys = [r["body"]["idempotency_key"] for r in self.http.requests("POST", START)]
                self.assertEqual(keys, [error.idempotency_key] * len(replies))

    def test_non_start_502_does_not_override_conflict(self):
        self.http.put("GET", BASE, Reply({"code": "backend_error", "message": "retained execution exe_first",
                                          "execution_id": "exe_first"}, 502), CONFLICT)
        with self.assertRaises(Error) as caught:
            self.client.get_sandbox(SID)
        error = caught.exception
        self.assertEqual((error.status_code, error.code, error.execution), (409, "invalid_state", None))
        self.assertEqual(len(self.http.requests("GET", BASE)), 2)

    def test_successful_start_replay_still_returns_execution(self):
        self.http.put("POST", START,
                      Reply({"code": "backend_error", "message": "start unconfirmed", "execution_id": "exe_first"}, 502),
                      execution(id="exe_first"))
        result = self.client.start_execution(SID, ExecuteRequest(command=["true"], idempotency_key="replay"))
        self.assertEqual((result.sandbox_id, result.id, result.state), (SID, "exe_first", "running"))
        self.assertEqual([r["body"]["idempotency_key"] for r in self.http.requests("POST", START)], ["replay"] * 2)

    def test_persistence_warning_survives_refusal_wrong_identity_or_cancellation(self):
        warning = Reply({"code": "unavailable", "execution_id": "exe_disk", "message": "accepted but not persisted"}, 503)
        for cancel_remote, replay, code in ((None, CONFLICT, "unavailable"), (None, execution(id="another"), "unavailable"),
                                           (None, Reply(b'{"id":'), "unavailable"),
                                           (True, CONFLICT, "cancel_unconfirmed"), (False, CONFLICT, "wait_timeout")):
            with self.subTest(cancel_remote=cancel_remote, replay=replay):
                self.http.records.clear()
                self.http.put("POST", START, warning, replay)
                token = CancellationToken()

                def backoff(_, cancel):
                    if cancel_remote is not None:
                        token.cancel()
                        cancel._check()

                with patch("execlet._transport._sleep", backoff), self.assertRaises(Error) as caught:
                    self.client.start_execution(SID, ExecuteRequest(command=["true"]), cancel=token, cancel_remote=cancel_remote is not False)
                error = caught.exception
                self.assertEqual((error.code, error.execution.id, error.execution.sandbox_id), (code, "exe_disk", SID))
                self.assertEqual([r["path"] for r in self.http.records], [START] * (1 if cancel_remote is False else 2))
                self.assertTrue(error.idempotency_key)
                self.assertTrue(all(r["body"]["idempotency_key"] == error.idempotency_key for r in self.http.records))

    def test_terminal_gap_before_bytes_and_resume_at_first_retained_byte(self):
        def stdout(end, data, truncated=False):
            return frame(end, "stdout", {"data": base64.b64encode(data).decode("ascii"), "truncated": truncated})

        path = BASE + "/terminals/term_one/events"
        offset, first_retained = 7, 2**32 + 19
        prefix, retained, tail = b"ok", b"\xff\x00\xe4\xb8\x96", b"\r\n"
        end = first_retained + len(retained)
        self.http.put("GET", "/v1/capabilities", {"capabilities": ["terminals.v1"]})
        self.http.put("GET", path,
                      stdout(offset + len(prefix), prefix) + stdout(end, retained, truncated=True),
                      stdout(end, retained) + stdout(end + len(tail), tail) + b"event: closed\ndata: {}\n\n")
        stream = self.client.stream_terminal(SID, "term_one", offset=offset)
        self.assertEqual(next(stream), prefix)
        with self.assertRaises(Error) as caught:
            next(stream)
        error = caught.exception
        self.assertEqual((error.code, error.resume_offset), ("terminal_gap", first_retained))
        resumed = self.client.stream_terminal(SID, "term_one", offset=error.resume_offset)
        self.assertEqual(list(resumed), [retained, tail])
        self.assertEqual([r["headers"]["Last-Event-ID"] for r in self.http.requests("GET", path)],
                         [str(offset), str(first_retained)])
