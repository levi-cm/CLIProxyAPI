import unittest

import batch_check as bc


class Protected(unittest.TestCase):
    def test_routing_credential_config_and_runner_paths(self):
        for path in ('sdk/cliproxy/auth/selector.go', 'sdk/cliproxy/auth/conductor_cooldown.go',
                     'internal/accountpolicy/reset.go', 'internal/accountpolicybindings/store.go',
                     'internal/config/config.go', 'sdk/config/config.go', 'internal/registry/model_registry.go',
                     'internal/registry/models/models.json', 'internal/store/gitstore.go', 'internal/auth/claude/oauth.go',
                     'sdk/auth/codex.go', 'internal/watcher/synthesizer/file.go', 'ops/idle-deploy/main.py',
                     'sdk/cliproxy/service_account_policy.go', 'internal/api/server_account_policy.go',
                     'internal/api/handlers/management/account_policy_companion.go', 'config.example.yaml',
                     'internal/claudereset/decide.go', 'sdk/cliproxy/service_claude_reset.go',
                     'sdk/cliproxy/claude_reset_observe.go',
                     'go.mod', 'go.sum'):
            self.assertTrue(bc.protected(path), path)

    def test_ordinary_paths_and_tests_are_not_protected(self):
        for path in ('internal/runtime/executor/claude_executor.go', 'internal/translator/claude/x.go',
                     'internal/api/handlers/management/handler.go', 'sdk/cliproxy/service.go',
                     'sdk/cliproxy/auth/selector_test.go', 'internal/config/testdata/a.yaml',
                     'docs/config.md', 'internal/api/server.go'):
            self.assertFalse(bc.protected(path), path)


class Summary(unittest.TestCase):
    def test_numstat_counts_runtime_lines_and_renames(self):
        rows = bc.numstat('10\t2\tinternal/api/server.go\n'
                          '100\t0\tinternal/api/server_test.go\n'
                          '-\t-\tassets/logo.png\n'
                          '3\t3\tinternal/{old => new}/x.go\n')
        self.assertEqual(rows[3], ('internal/new/x.go', 6))
        s = bc.summarize(rows)
        self.assertEqual(s['non_test_lines'], 18)
        self.assertEqual(s['protected'], [])
        self.assertNotIn('internal/api/server_test.go', s['runtime_files'])

    def test_unused_provider_only(self):
        s = bc.summarize(bc.numstat('5\t1\tinternal/runtime/executor/antigravity_executor.go\n'
                                    '2\t0\tinternal/translator/gemini/x.go\n'))
        self.assertTrue(s['unused_providers_only'])
        s = bc.summarize(bc.numstat('5\t1\tinternal/runtime/executor/antigravity_executor.go\n'
                                    '2\t0\tinternal/runtime/executor/claude_executor.go\n'))
        self.assertFalse(s['unused_providers_only'])


class Lane(unittest.TestCase):
    def base(self, **kw):
        info = {'in_fork': False, 'runtime_files': ['internal/api/server.go'], 'unused_providers_only': False,
                'protected': [], 'non_test_lines': 40}
        info.update(kw)
        return info

    def test_lanes(self):
        self.assertEqual(bc.lane(self.base()), 'queue')
        self.assertEqual(bc.lane(self.base(protected=['sdk/cliproxy/auth/selector.go'])), 'operator')
        self.assertEqual(bc.lane(self.base(non_test_lines=bc.MAX_BATCH_LINES + 1)), 'operator')
        self.assertEqual(bc.lane(self.base(in_fork=True)), 'skip')
        self.assertEqual(bc.lane(self.base(runtime_files=[])), 'skip')
        self.assertEqual(bc.lane(self.base(unused_providers_only=True)), 'skip')


if __name__ == '__main__':
    unittest.main()
