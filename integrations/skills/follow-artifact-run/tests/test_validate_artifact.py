"""Read-only validator checks against small temporary artifact packages."""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
SCRIPT = Path(__file__).resolve().parents[1] / 'scripts/validate_artifact.py'
spec = importlib.util.spec_from_file_location('artifact_validator', SCRIPT)
validator = importlib.util.module_from_spec(spec)
spec.loader.exec_module(validator)
EXAMPLE = Path(__file__).resolve().parent / 'fixtures/webhook-state/artifact.json'


class ValidatorTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.manifest = self.root / 'artifact.draft.json'
        self.data = json.loads(EXAMPLE.read_text())
        self.data['files'] = ['helpers/check.py']
        (self.root / 'helpers').mkdir()
        (self.root / 'helpers/check.py').write_text("raise RuntimeError('MUST NOT EXECUTE')\n")
        self.write()

    def write(self):
        self.manifest.write_text(json.dumps(self.data))

    def test_valid_draft_has_no_side_effects(self):
        before = {str(p.relative_to(self.root)): p.read_bytes() for p in self.root.rglob('*') if p.is_file()}
        result = validator.validate(self.manifest)
        self.assertTrue(result['valid'])
        self.assertTrue(result['draft_filename'])
        self.assertEqual(before, {str(p.relative_to(self.root)): p.read_bytes() for p in self.root.rglob('*') if p.is_file()})

    def test_declared_missing_file(self):
        self.data['files'].append('missing.py'); self.write()
        with self.assertRaises(OSError): validator.validate(self.manifest)

    def test_escaping_and_noncanonical_paths(self):
        for name in ['../outside', '/etc/passwd', 'helpers/../check.py', './helpers/check.py', 'helpers//check.py', 'C:\\outside']:
            with self.subTest(name=name):
                self.data['files'] = [name]; self.write()
                with self.assertRaises(ValueError): validator.validate(self.manifest)

    def test_symlinks_and_special_files(self):
        (self.root / 'alias').symlink_to(self.root / 'helpers', target_is_directory=True)
        (self.root / 'link.py').symlink_to(self.root / 'helpers/check.py')
        os.mkfifo(self.root / 'fifo')
        for name in ['alias/check.py', 'link.py', 'helpers', 'fifo', self.manifest.name]:
            with self.subTest(name=name):
                self.data['files'] = [name]; self.write()
                with self.assertRaises(ValueError): validator.validate(self.manifest)
        self.data['files'] = []; self.write()
        path = self.root / 'linked-manifest.json'; path.symlink_to(self.manifest)
        with self.assertRaises(ValueError): validator.validate(path)

    def test_duplicate_collection_ids(self):
        for key in ['inputs', 'repositories', 'procedure', 'expectations']:
            with self.subTest(key=key):
                original = list(self.data[key])
                if not original: original = [{'id': 'repo', 'purpose': 'test'}]
                self.data[key] = original + [original[0]]; self.write()
                with self.assertRaises(ValueError): validator.validate(self.manifest)
                self.data[key] = [] if key == 'repositories' else original

    def test_input_types(self):
        for kind, value in [('integer', True), ('boolean', 'true'), ('string', 1), ('number', False)]:
            with self.subTest(kind=kind):
                self.data['inputs'][0].update(type=kind, default=value); self.write()
                with self.assertRaises(ValueError): validator.validate(self.manifest)
        self.data['inputs'][0].update(type='integer', default=1.0); self.write()
        self.assertTrue(validator.validate(self.manifest)['valid'])

    def test_strict_json_and_schema(self):
        for text in ['{"id":"one","id":"two"}', '{"value":NaN}', '{"value":1e999}', '{"extra":true}', 'null', '{']:
            with self.subTest(text=text):
                self.manifest.write_text(text)
                with self.assertRaises(ValueError): validator.validate(self.manifest)

    def test_manifest_bound(self):
        self.manifest.write_bytes(b' ' * ((1 << 20)+1))
        with self.assertRaises(ValueError): validator.validate(self.manifest)

    def test_cli_reports_invalid_without_creating_files(self):
        self.data['files'] = ['missing.py']; self.write()
        r = subprocess.run([sys.executable, str(SCRIPT), str(self.manifest), '--json'], capture_output=True, text=True)
        self.assertEqual(r.returncode, 1)
        self.assertFalse(json.loads(r.stdout)['valid'])
        self.assertFalse((self.root / 'missing.py').exists())


class EnvironmentTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        base = json.loads(EXAMPLE.read_text())
        base['files'] = []
        self.env = dict(base, id='env', kind='environment',
                        inputs=[{'id': 'repo_dir', 'type': 'string', 'default': '/repo', 'description': 'Checkout.'},
                                {'id': 'port', 'type': 'integer', 'default': 3000, 'description': 'Port.'}],
                        expectations=[dict(base['expectations'][0], id='api-ready')],
                        provides=[{'id': 'api', 'shell': 'app', 'description': 'API', 'ready': 'api-ready'}])
        self.scenario = dict(base, id='scenario',
                             inputs=[{'id': 'worktree', 'type': 'string', 'default': '/wt', 'description': 'PR worktree.'}],
                             environment={'path': '../../envs/env/artifact.json',
                                          'inputs': {'repo_dir': {'from_input': 'worktree'}, 'port': 3100}})
        (self.root / 'envs/env').mkdir(parents=True)
        (self.root / 'scenarios/s').mkdir(parents=True)
        self.env_path = self.root / 'envs/env/artifact.json'
        self.path = self.root / 'scenarios/s/artifact.json'
        self.write()

    def write(self):
        self.env_path.write_text(json.dumps(self.env))
        self.path.write_text(json.dumps(self.scenario))

    def invalid(self):
        self.write()
        with self.assertRaises((ValueError, OSError)): validator.validate(self.path)

    def test_valid_environment_and_reference(self):
        self.assertEqual(validator.validate(self.env_path)['kind'], 'environment')
        result = validator.validate(self.path)
        self.assertEqual(result['kind'], 'scenario')
        self.assertEqual(result['environment']['id'], 'env')

    def test_reference_by_id_inside_a_workspace(self):
        self.scenario['environment'] = dict(self.scenario['environment'], id='env')
        self.scenario['environment'].pop('path')
        self.invalid()  # outside a workspace an id cannot resolve
        (self.root / 'workspace.json').write_text('{}')
        self.write()
        self.assertEqual(validator.validate(self.path)['environment']['id'], 'env')
        self.scenario['environment']['path'] = '../../envs/env/artifact.json'
        self.invalid()  # id and path together are rejected

    def test_environment_requires_provides_and_ready_expectation(self):
        changes = {'missing': lambda e: e.pop('provides'),
                   'unknown-ready': lambda e: e['provides'][0].update(ready='missing'),
                   'duplicate-id': lambda e: e['provides'].append(dict(e['provides'][0])),
                   'empty': lambda e: e.update(provides=[])}
        for name, change in changes.items():
            with self.subTest(name=name):
                self.setUp(); change(self.env); self.write()
                with self.assertRaises(ValueError): validator.validate(self.env_path)

    def test_scenario_cannot_declare_provides_and_environment_cannot_nest(self):
        self.scenario['provides'] = self.env['provides']; self.invalid()
        self.setUp(); self.env['environment'] = {'path': 'other.json', 'inputs': {}}; self.write()
        with self.assertRaises(ValueError): validator.validate(self.env_path)

    def test_reference_must_be_environment(self):
        self.env.pop('kind'); self.env.pop('provides'); self.invalid()

    def test_reference_paths(self):
        for ref in ['/abs/artifact.json', '../../envs/./env/artifact.json', '../../envs//env/artifact.json',
                    '../../envs/env/missing.json', '../../envs/env', 'artifact.json', 'C:\\env.json']:
            with self.subTest(ref=ref):
                self.scenario['environment']['path'] = ref; self.invalid()

    def test_symlinked_reference(self):
        (self.root / 'link').symlink_to(self.root / 'envs', target_is_directory=True)
        self.scenario['environment']['path'] = '../../link/env/artifact.json'; self.invalid()

    def test_bindings(self):
        for inputs in [{'unknown': 'x'}, {'port': '3100'}, {'repo_dir': 1},
                       {'repo_dir': {'from_input': 'missing'}}, {'port': {'from_input': 'worktree'}},
                       {'repo_dir': {'from_input': 'worktree', 'extra': 1}}]:
            with self.subTest(inputs=inputs):
                self.scenario['environment']['inputs'] = inputs; self.invalid()

    def test_invalid_environment_manifest_rejects_scenario(self):
        self.env['files'] = ['missing.py']; self.invalid()


class ReportSchemaTests(unittest.TestCase):
    def setUp(self):
        from jsonschema import Draft202012Validator
        schema = json.loads((SCRIPT.parents[1] / 'references/report.schema.json').read_text())
        self.validator = Draft202012Validator(schema)
        self.ref = {'kind': 'command', 'path': '/d/events.jsonl', 'locator': 'command 1', 'sha256': 'd' * 64}
        self.report = {
            'format': 'follow-agent-report/v0', 'attempt_id': 'a', 'kind': 'environment',
            'artifact': {'id': 'env', 'snapshot': '/s', 'hashes': {'artifact.json': 'a' * 64}},
            'skill': {'name': 'follow-artifact-run', 'hashes': {'SKILL.md': 'b' * 64}},
            'inputs': {}, 'repository_bindings': {}, 'sessions': [{'id': 's', 'directory': '/d'}],
            'capture': {'integrity': 'verified', 'completeness': 'scoped', 'limitations': []},
            'execution': 'completed', 'procedure_status': 'followed',
            'steps': [{'id': 'start', 'status': 'pass', 'reason': 'started', 'evidence': [self.ref]}],
            'expectations': [{'id': 'ready', 'status': 'pass', 'reason': 'ready', 'evidence': [self.ref]}],
            'cleanup': {'status': 'deferred', 'reason': 'handed off', 'evidence': []},
            'verdict': 'passed', 'deviations': [], 'limitations': [],
            'handoff': {'session': 's', 'shells': ['app'], 'endpoints': {'api': 'http://127.0.0.1:1'},
                        'owned_resources': ['state dir'], 'deferred_cleanup': 'run cleanup.py'}}

    def valid(self):
        return self.validator.is_valid(self.report)

    def test_environment_handoff_may_pass_with_deferred_cleanup(self):
        self.assertTrue(self.valid())

    def test_live_handoff_integrity(self):
        self.report['capture']['integrity'] = 'unverified'; self.assertTrue(self.valid())
        self.report['capture']['integrity'] = 'failed'; self.assertFalse(self.valid())
        self.setUp(); self.report.pop('handoff'); self.report.update(kind='scenario', cleanup={'status': 'completed', 'reason': 'done', 'evidence': []})
        self.report['capture']['integrity'] = 'unverified'; self.assertFalse(self.valid())

    def test_deferred_cleanup_requires_environment_handoff(self):
        self.report.pop('handoff'); self.assertFalse(self.valid())
        self.setUp(); self.report['kind'] = 'scenario'; self.assertFalse(self.valid())
        self.setUp(); self.report.pop('kind'); self.assertFalse(self.valid())

    def test_scenario_environment_link_limits_verdict(self):
        self.report.update(kind='scenario', cleanup={'status': 'completed', 'reason': 'done', 'evidence': []})
        self.report.pop('handoff')
        self.report['environment'] = {'artifact_id': 'env', 'report': '/r', 'report_sha256': 'c' * 64, 'verdict': 'passed'}
        self.assertTrue(self.valid())
        self.report['environment']['verdict'] = 'failed'; self.assertFalse(self.valid())
        self.report.update(verdict='failed'); self.assertFalse(self.valid())
        self.report.update(verdict='unknown', execution='completed'); self.assertFalse(self.valid())
        self.report.update(verdict='unknown', execution='blocked'); self.assertTrue(self.valid())
        self.report['kind'] = 'environment'; self.assertFalse(self.valid())


if __name__ == '__main__':
    unittest.main()
