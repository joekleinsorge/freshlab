import copy
import importlib.util
from pathlib import Path
import tempfile
import io
import tarfile
import unittest

path = Path(__file__).resolve().parents[2] / 'scripts/check-config-regressions.py'
spec = importlib.util.spec_from_file_location('config_regressions', path)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class ConfigRegressionTest(unittest.TestCase):
    def report(self):
        return {'SchemaVersion': 2, 'Results': [{'Target': 'app.yaml', 'Misconfigurations': [
            {'ID': 'KSV-0014', 'Message': 'Container app has a writable root',
             'Severity': 'HIGH', 'Status': 'FAIL'}]}]}

    def test_only_unchanged_sources_can_retain_existing_findings(self):
        with tempfile.TemporaryDirectory() as directory:
            base, head = Path(directory) / 'base', Path(directory) / 'head'
            base.mkdir(); head.mkdir()
            (base / 'app.yaml').write_text('original workload')
            (head / 'app.yaml').write_text('original workload')
            report = self.report()
            added, retained = module.assess(report, report, base, head)
            self.assertFalse(added)
            self.assertEqual(sum(retained.values()), 1)
            (head / 'app.yaml').write_text('changed workload with the same security finding')
            added, _ = module.assess(report, report, base, head)
            self.assertEqual(sum(added.values()), 1)

    def test_duplicates_new_rules_and_new_resources_fail(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'app.yaml').write_text('workload')
            before = self.report()
            for mutation in ('duplicate', 'rule', 'resource'):
                after = copy.deepcopy(before)
                problems = after['Results'][0]['Misconfigurations']
                if mutation == 'duplicate': problems.append(copy.deepcopy(problems[0]))
                if mutation == 'rule': problems[0]['ID'] = 'KSV-0017'
                if mutation == 'resource': problems[0]['Message'] = 'Container another has a writable root'
                with self.subTest(mutation=mutation):
                    added, _ = module.assess(before, after, root, root)
                    self.assertTrue(added)

    def test_missing_reports_and_outside_targets_cannot_pass(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with self.assertRaises(ValueError): module.findings({}, root)
            report = self.report()
            report['Results'][0]['Target'] = '../outside.yaml'
            with self.assertRaises(ValueError): module.findings(report, root)

    def test_virtual_chart_templates_are_bound_to_the_vendored_archive(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            charts = root / 'apps/example/charts'
            charts.mkdir(parents=True)
            def archive(content):
                with tarfile.open(charts / 'example-1.0.tgz', 'w:gz') as output:
                    member = tarfile.TarInfo('example/templates/deployment.yaml')
                    member.size = len(content)
                    output.addfile(member, io.BytesIO(content))
            archive(b'first workload')
            target = root / 'apps/example/charts/example/templates/deployment.yaml'
            first = module.source_digest(root, target)
            self.assertEqual(first, module.source_digest(root, target))
            archive(b'changed workload')
            self.assertNotEqual(first, module.source_digest(root, target))


class ConfigExceptionTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name)
        charts = self.root / 'system/example/charts'
        charts.mkdir(parents=True)
        self.archive = charts / 'example-1.0.tgz'
        self.write_archive(b'workload')
        self.target = 'system/example/charts/example/templates/deployment.yaml'

    def tearDown(self):
        self.directory.cleanup()

    def write_archive(self, content):
        with tarfile.open(self.archive, 'w:gz') as output:
            member = tarfile.TarInfo('example/templates/deployment.yaml')
            member.size = len(content)
            output.addfile(member, io.BytesIO(content))

    def report(self, count):
        problem = {'ID': 'KSV-0014', 'Message': 'writable root', 'Severity': 'HIGH', 'Status': 'FAIL'}
        return {'SchemaVersion': 2, 'Results': [{'Target': self.target, 'Misconfigurations': [problem] * count}]}

    def exceptions(self, count=1, **overrides):
        entry = {'archive': 'system/example/charts/example-1.0.tgz',
                 'sha256': module.hashlib.sha256(self.archive.read_bytes()).hexdigest(),
                 'reviewed': '2026-12-10', 'reasons': {'KSV-0014': 'upstream template'},
                 'findings': [{'target': self.target, 'id': 'KSV-0014', 'count': count}]}
        entry.update(overrides)
        return {'exceptions': [entry]}

    def regressions(self, count):
        empty = {'SchemaVersion': 2, 'Results': []}
        added, _ = module.assess(empty, self.report(count), self.root, self.root)
        return added

    def test_reviewed_findings_are_accepted_up_to_their_count(self):
        allowed, warnings = module.load_exceptions(self.exceptions(count=2), self.root)
        self.assertFalse(warnings)
        failing, accepted = module.apply_exceptions(self.regressions(2), allowed)
        self.assertFalse(failing)
        self.assertEqual(sum(accepted.values()), 2)
        failing, accepted = module.apply_exceptions(self.regressions(3), allowed)
        self.assertEqual(sum(failing.values()), 1)

    def test_a_changed_chart_invalidates_its_exception(self):
        exceptions = self.exceptions()
        self.write_archive(b'upgraded workload')
        allowed, warnings = module.load_exceptions(exceptions, self.root)
        self.assertTrue(warnings)
        failing, _ = module.apply_exceptions(self.regressions(1), allowed)
        self.assertEqual(sum(failing.values()), 1)

    def test_other_rules_and_files_are_not_covered(self):
        allowed, _ = module.load_exceptions(self.exceptions(), self.root)
        report = self.report(1)
        report['Results'][0]['Misconfigurations'][0]['ID'] = 'KSV-0017'
        added, _ = module.assess({'SchemaVersion': 2, 'Results': []}, report, self.root, self.root)
        failing, _ = module.apply_exceptions(added, allowed)
        self.assertEqual(sum(failing.values()), 1)

    def test_a_manifest_exception_is_bound_to_that_file_and_its_content(self):
        manifest = self.root / 'apps/app/app.yaml'
        manifest.parent.mkdir(parents=True)
        manifest.write_text('kind: Deployment\n')
        entry = {'manifest': 'apps/app/app.yaml',
                 'sha256': module.hashlib.sha256(manifest.read_bytes()).hexdigest(),
                 'reviewed': '2026-12-27', 'reasons': {'KSV-0014': 'image writes to its root'},
                 'findings': [{'target': 'apps/app/app.yaml', 'id': 'KSV-0014', 'count': 1}]}
        problem = {'ID': 'KSV-0014', 'Message': 'writable root', 'Severity': 'HIGH', 'Status': 'FAIL'}
        report = {'SchemaVersion': 2, 'Results': [{'Target': 'apps/app/app.yaml', 'Misconfigurations': [problem]}]}
        added, _ = module.assess({'SchemaVersion': 2, 'Results': []}, report, self.root, self.root)
        allowed, warnings = module.load_exceptions({'exceptions': [entry]}, self.root)
        failing, accepted = module.apply_exceptions(added, allowed)
        self.assertFalse(warnings or failing)
        self.assertEqual(sum(accepted.values()), 1)
        manifest.write_text('kind: Deployment\nedited: true\n')
        added, _ = module.assess({'SchemaVersion': 2, 'Results': []}, report, self.root, self.root)
        allowed, warnings = module.load_exceptions({'exceptions': [entry]}, self.root)
        self.assertTrue(warnings)
        failing, _ = module.apply_exceptions(added, allowed)
        self.assertEqual(sum(failing.values()), 1)
        with self.assertRaises(ValueError):
            module.load_exceptions({'exceptions': [{**entry, 'archive': 'x.tgz'}]}, self.root)

    def test_malformed_exceptions_are_rejected(self):
        bad = [
            self.exceptions(reasons={}),
            self.exceptions(reviewed=''),
            self.exceptions(archive='apps/plain.yaml'),
            self.exceptions(findings=[{'target': 'apps/app.yaml', 'id': 'KSV-0014', 'count': 1}]),
            self.exceptions(findings=[{'target': self.target, 'id': 'KSV-0014', 'count': 0}]),
            {'exceptions': {}},
        ]
        for document in bad:
            with self.subTest(document=document), self.assertRaises((ValueError, KeyError)):
                module.load_exceptions(document, self.root)

    def test_repository_exceptions_match_their_archives(self):
        repo = Path(__file__).resolve().parents[2]
        document = module.json.loads((repo / '.github/config-exceptions.json').read_text())
        allowed, warnings = module.load_exceptions(document, repo)
        self.assertFalse(warnings, 'An excepted chart changed: review its findings and update the digest')
        self.assertTrue(allowed)
