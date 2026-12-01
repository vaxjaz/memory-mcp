import io
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

from package import bundle_tar_mode, packaged_documentation, source_identity, verified_source_commit


class OfflineBundleTests(unittest.TestCase):
    def test_uncommitted_changes_reject_provenance_unless_explicitly_allowed(self):
        head = 'c' * 40
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            dirty = subprocess.CompletedProcess(['git'], 0, ' M internal/hooks/command.go\n', '')
            clean = subprocess.CompletedProcess(['git'], 0, '', '')
            with patch('package.subprocess.check_output', return_value=head):
                with patch('package.subprocess.run', return_value=dirty):
                    with self.assertRaises(ValueError):
                        verified_source_commit(root)
                    self.assertEqual(verified_source_commit(root, allow_dirty=True), head)
                with patch('package.subprocess.run', return_value=clean):
                    self.assertEqual(verified_source_commit(root), head)

    def test_builds_of_one_uncommitted_commit_are_told_apart_by_their_tree(self):
        """Two test builds of the same commit differ, and the stamp says so."""
        def run(*args):
            return subprocess.run(['git', '-C', str(root), *args], check=True, capture_output=True, text=True).stdout.strip()

        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            run('init', '-q')
            run('config', 'user.email', 'fixture@example.invalid')
            run('config', 'user.name', 'fixture')
            (root / '.gitignore').write_text('ignored/\n', encoding='utf-8')
            (root / 'cmd').mkdir()
            (root / 'cmd' / 'main.go').write_text('package main\n', encoding='utf-8')
            run('add', '.')
            run('commit', '-q', '-m', 'first')
            head = run('rev-parse', 'HEAD')
            committed = run('rev-parse', 'HEAD^{tree}')

            # A clean tree is identified by its commit.
            self.assertEqual(source_identity(root), (head, committed, False))
            self.assertEqual(source_identity(root, None, True), (head, committed, False))

            # An uncommitted change, tracked or not, makes another tree of the same commit.
            (root / 'cmd' / 'main.go').write_text('package main\nfunc main() {}\n', encoding='utf-8')
            (root / 'extra.txt').write_text('untracked', encoding='utf-8')
            (root / 'ignored').mkdir()
            (root / 'ignored' / 'cache.bin').write_bytes(b'not part of the build')
            first = source_identity(root, None, True)
            self.assertEqual(first[0], head)
            self.assertTrue(first[2])
            self.assertNotEqual(first[1], committed)
            status = run('status', '--porcelain')

            # The next change is yet another tree, and the checkout's index is never touched.
            (root / 'extra.txt').write_text('changed', encoding='utf-8')
            second = source_identity(root, None, True)
            self.assertNotEqual(first[1], second[1])
            self.assertEqual(run('status', '--porcelain'), status)
            self.assertEqual(run('diff', '--cached', '--name-only'), '')

            # Ignored files do not change the identity.
            (root / 'ignored' / 'cache.bin').write_bytes(b'still ignored')
            self.assertEqual(source_identity(root, None, True)[1], second[1])

    def test_archived_source_requires_matching_provenance_and_rejects_conflicting_head(self):
        sha = 'a' * 40
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            with patch('package.subprocess.check_output', side_effect=OSError):
                with self.assertRaises(ValueError):
                    verified_source_commit(root, sha)
                (root / '.source-commit').write_text(sha)
                self.assertEqual(verified_source_commit(root, sha), sha)
                with self.assertRaises(ValueError):
                    verified_source_commit(root, 'b' * 40)
            with patch('package.subprocess.check_output', return_value='b' * 40):
                with self.assertRaises(ValueError):
                    verified_source_commit(root, sha)

    def test_agent_documentation_uses_the_embedded_source(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            install = root / "docs/AGENT_INSTALL.md"
            install.parent.mkdir()
            install.write_text("Installation instructions")
            guide = root / "internal/server/guide.md"
            guide.parent.mkdir(parents=True)
            guide.write_text("Embedded agent instructions")
            docs = packaged_documentation(root)
            self.assertEqual(docs[Path("docs/AGENT_INSTALL.md")], install)
            self.assertEqual(docs[Path("docs/AGENT_GUIDE.md")], guide)

    def test_unix_archive_is_executable_even_from_nonexecutable_builder_files(self):
        with tempfile.TemporaryDirectory() as root:
            bundle = Path(root) / 'bundle'
            bundle.mkdir()
            binary = bundle / 'memory-mcp'
            binary.write_bytes(b'synthetic executable fixture')
            binary.chmod(0o644)
            (bundle / 'README.md').write_text('fixture', encoding='utf-8')
            output = io.BytesIO()
            with tarfile.open(fileobj=output, mode='w:gz') as archive:
                archive.add(bundle, arcname='bundle', filter=bundle_tar_mode)
            output.seek(0)
            with tarfile.open(fileobj=output, mode='r:gz') as archive:
                self.assertEqual(archive.getmember('bundle/memory-mcp').mode, 0o755)
                self.assertEqual(archive.getmember('bundle/README.md').mode, 0o644)
                self.assertEqual(archive.getmember('bundle').mode, 0o755)
