import json
import pathlib
import tempfile
import unittest

import notices


class NoticeTests(unittest.TestCase):
    def test_preserves_nested_notices_and_declared_metadata_without_approval(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            source, crate = root / 'source', root / 'crate'
            source.mkdir(); crate.mkdir()
            (source / 'LICENSE').write_text('MIT fixture')
            (crate / 'LICENSES').mkdir()
            (crate / 'LICENSES/MIT.txt').write_text('MIT fixture')
            (crate / 'lib.rs').write_text('// SPDX-FileCopyrightText: fixture holder\nfn main() {}')
            (crate / 'vendor').mkdir()
            (crate / 'vendor' / 'NOTICE').write_text('retained third-party attribution')
            packages = {'packages': [{'name': 'crate', 'version': '1.0', 'license': 'Apache-2.0',
                                      'source': 'registry', 'manifest_path': str(crate / 'Cargo.toml')}]}
            destination = root / 'output'
            notices.collect(packages, source, destination)
            self.assertEqual((destination / 'crate-1.0/vendor/NOTICE').read_text(), 'retained third-party attribution')
            self.assertEqual((destination / 'crate-1.0/LICENSES/MIT.txt').read_text(), 'MIT fixture')
            self.assertIn('SPDX-FileCopyrightText: fixture holder', (destination / 'crate-1.0/SPDX-copyrights.txt').read_text())
            inventory = json.loads((destination / 'inventory.json').read_text())
            self.assertEqual(inventory['status'], 'notices_not_license_approval')
            self.assertEqual(len(inventory['packages']), 2)
            with self.assertRaises(ValueError): notices.collect(packages, source, destination)

    def test_missing_notice_escaping_path_and_symlink_never_publish_partial_output(self):
        for mode in ('missing', 'symlink', 'escape', 'identity', 'license'):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                root = pathlib.Path(directory)
                source, crate = root / 'source', root / 'crate'
                source.mkdir(); crate.mkdir()
                (source / 'LICENSE').write_text('MIT fixture')
                package = {'name': 'crate', 'version': '1.0', 'license': 'MIT', 'source': 'registry', 'manifest_path': str(crate / 'Cargo.toml')}
                if mode == 'symlink': (crate / 'LICENSE').symlink_to(source / 'LICENSE')
                if mode == 'escape':
                    (root / 'private').write_text('outside package')
                    package['license_file'] = '../private'
                if mode == 'identity': package['name'] = '../escape'
                if mode == 'license':
                    (crate / 'LICENSE').write_text('unreviewed license fixture')
                    package['license'] = 'SSPL-1.0'
                with self.assertRaises(ValueError): notices.collect({'packages': [package]}, source, root / 'output')
                self.assertFalse((root / 'output').exists())
                self.assertEqual(list(root.glob('.notices-*')), [])

    def test_supplement_requires_matching_license_revision_and_file_digest(self):
        import hashlib
        for mode in ('valid', 'revision', 'license', 'digest', 'escape'):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                root = pathlib.Path(directory)
                source, crate, supplements = root / 'source', root / 'crate', root / 'supplements'
                for path in (source, crate, supplements): path.mkdir()
                (source / 'LICENSE').write_text('MIT fixture')
                (crate / '.cargo_vcs_info.json').write_text(json.dumps({'git': {'sha1': 'reviewed-revision'}}))
                data = b'retained upstream notice'
                (supplements / 'LICENSE.txt').write_bytes(data)
                record = {'license': 'MIT', 'vcs_revision': 'reviewed-revision', 'files': [
                    {'name': 'LICENSE.txt', 'sha256': hashlib.sha256(data).hexdigest(), 'source': 'https://example.test/pinned/LICENSE', 'role': 'upstream_license'}]}
                if mode == 'revision': record['vcs_revision'] = 'other-revision'
                if mode == 'license': record['license'] = 'other-license'
                if mode == 'digest': record['files'][0]['sha256'] = '0' * 64
                if mode == 'escape': record['files'][0]['name'] = '../outside'
                (supplements / 'manifest.json').write_text(json.dumps({'crate-1.0': record}))
                metadata = {'packages': [{'name': 'crate', 'version': '1.0', 'license': 'MIT', 'source': 'registry', 'manifest_path': str(crate / 'Cargo.toml')}]}
                if mode == 'valid':
                    notices.collect(metadata, source, root / 'output', supplements)
                    self.assertEqual((root / 'output/crate-1.0/LICENSE.txt').read_bytes(), data)
                else:
                    with self.assertRaises(ValueError): notices.collect(metadata, source, root / 'output', supplements)
                    self.assertFalse((root / 'output').exists())
