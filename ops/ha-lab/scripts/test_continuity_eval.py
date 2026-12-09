"""Synthetic-data tests for continuity_eval.py."""
import unittest

import continuity_eval as ce


def attempt(key, site, status=200, error_code=""):
    return {"key": key, "site": site, "status": status, "error_code": error_code}


def tried(status, attempts, latency=20.0, error=""):
    return {"status": status, "error": error, "latency_ms": latency, "attempts": attempts}


def conversation(b_tries, a_key="key1", next_turn=None):
    turns = [{"turn": n, "phase": "a", "tries": [tried(200, [attempt(a_key, "a")])]} for n in (1, 2, 3)]
    turns.append({"turn": 4, "phase": "b", "tries": b_tries})
    if next_turn:
        turns.append({"turn": 5, "phase": "b", "tries": next_turn})
    return {"session": "s1", "turns": turns}


class ConversationTests(unittest.TestCase):
    def test_label_key_never_returns_raw_keys(self):
        keys = {"key1": "lab-aaa", "key2": "lab-bbb"}
        self.assertEqual([ce.label_key(k, keys) for k in ("lab-bbb", "lab-zzz", "")], ["key2", "other", "none"])

    def test_replay_keeps_tokens_and_drops_message_ids(self):
        output = [{"id": "rs_1", "type": "reasoning", "summary": [], "encrypted_content": "tok"},
                  {"id": "rs_2", "type": "reasoning", "summary": []},
                  {"id": "msg_1", "type": "message", "role": "assistant", "status": "completed",
                   "content": [{"type": "output_text", "text": "x"}]}]
        self.assertEqual(ce.replay(output), [
            {"id": "rs_1", "type": "reasoning", "summary": [], "encrypted_content": "tok"},
            {"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "x"}]}])
        self.assertEqual(ce.replay(None), [])
        self.assertEqual(ce.user_message("hi")["content"][0], {"type": "input_text", "text": "hi"})

    def test_same_key_on_b_is_kept_but_marked_as_chance(self):
        v = ce.conversation_verdict(conversation([tried(200, [attempt("key1", "b")])],
                                                 next_turn=[tried(200, [attempt("key1", "b")])]))
        self.assertEqual((v["verdict"], v["next_turn"]), (ce.KEPT, "200"))
        self.assertIn("chance", v["reason"])

    def test_other_key_with_400_then_retry_success_is_lost(self):
        v = ce.conversation_verdict(conversation([
            tried(400, [attempt("key2", "b", 400, "invalid_encrypted_content")], error="thinking_signature_invalid"),
            tried(200, [attempt("key1", "b")]),
        ]))
        self.assertEqual(v["verdict"], ce.LOST)
        self.assertEqual((v["b_key"], v["b_first"], v["b_retries"], v["b_recovered"]),
                         ("key2", "400 thinking_signature_invalid", 1, True))

    def test_turn_served_by_a_is_not_measured(self):
        v = ce.conversation_verdict(conversation([tried(200, [attempt("key1", "a")])]))
        self.assertEqual(v["verdict"], ce.NOT_MEASURED)

    def test_unstable_a_keys_or_failed_a_turn_are_not_measured(self):
        conv = conversation([tried(200, [attempt("key1", "b")])])
        conv["turns"][1]["tries"] = [tried(200, [attempt("key2", "a")])]
        self.assertIn("one key", ce.conversation_verdict(conv)["reason"])
        conv["turns"][1]["tries"] = [tried(502, [])]
        self.assertIn("turn 2", ce.conversation_verdict(conv)["reason"])

    def test_scenario_verdict(self):
        kept = {"verdict": ce.KEPT, "kept": True}
        lost = {"verdict": ce.LOST, "kept": False}
        skipped = {"verdict": ce.NOT_MEASURED, "kept": False}
        self.assertEqual(ce.conversations_verdict([kept, kept])[0], ce.KEPT)
        verdict, summary = ce.conversations_verdict([kept, lost, skipped])
        self.assertEqual(verdict, ce.LOST)
        self.assertIn("1/2", summary)
        self.assertEqual(ce.conversations_verdict([skipped])[0], ce.NOT_MEASURED)


class QuotaTests(unittest.TestCase):
    def quota(self, b):
        return {
            "warmup": [tried(200, [attempt("key1", "a")]), tried(200, [attempt("key2", "a")])],
            "learn": [tried(200, [attempt("key1", "a", 429, "usage_limit_reached"), attempt("key2", "a")])],
            "a_after": [tried(200, [attempt("key2", "a")], latency=10.0)] * 4,
            "b": b, "quota_active_through_b": True,
        }

    def test_b_probing_key1_is_lost(self):
        b = [tried(200, [attempt("key1", "b", 429), attempt("key2", "b")], latency=40.0)] + \
            [tried(200, [attempt("key2", "b")])] * 5
        v = ce.quota_verdict(self.quota(b))
        self.assertEqual(v["verdict"], "quota knowledge lost (re-learned)")
        self.assertEqual((v["stats"]["b"]["key1_429"], v["stats"]["b"]["extra"]), (1, 1))

    def test_b_avoiding_key1_is_kept(self):
        v = ce.quota_verdict(self.quota([tried(200, [attempt("key2", "b")])] * 6))
        self.assertEqual(v["verdict"], "quota knowledge kept")

    def test_preconditions_make_it_not_measured(self):
        q = self.quota([tried(200, [attempt("key2", "b")])] * 6)
        q["learn"] = [tried(200, [attempt("key2", "a")])]
        q["quota_active_through_b"] = False
        v = ce.quota_verdict(q)
        self.assertEqual(v["verdict"], ce.NOT_MEASURED)
        self.assertIn("never saw a key1 429", v["reason"])
        self.assertIn("expired", v["reason"])

    def test_markdown_has_both_tables(self):
        conv_trial = {"verdicts": [ce.conversation_verdict(conversation([tried(200, [attempt("key2", "b")])]))],
                      "gap_s": 1.5, "checks": {"violations": [], "topology": [], "notes": []}, "errors": []}
        b = [tried(200, [attempt("key1", "b", 429), attempt("key2", "b")])]
        quota_trial = {"verdict": ce.quota_verdict(self.quota(b)), "checks": {}, "errors": ["x|y"]}
        text = "\n".join(ce.scenario_markdown("proxy-crash", conv_trial, quota_trial))
        self.assertIn("**Conversation: continuity lost.**", text)
        self.assertIn("**Quota: quota knowledge lost (re-learned).**", text)
        self.assertIn("| B after failover | 1 | 1 | 1 | 1 | 1 | 0 |", text)
        self.assertIn("x&#124;y", text)


if __name__ == "__main__":
    unittest.main()
