"""Setext headings (text underlined with === or ---) were invisible to the
heading check, so renaming or deleting one passed validation."""

import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO_ROOT / "skills" / "caveman-compress"))

from scripts.validate import validate  # noqa: E402

DOC = """Configuration Options
=====================

Set these options before you start the server.

# Usage

Start the server and then wait for it.

Rollback Steps
--------------

Stop the server and restore the backup.
"""


def run_validate(orig, comp):
    with tempfile.TemporaryDirectory() as tmp:
        o, c = Path(tmp) / "a.original.md", Path(tmp) / "a.md"
        o.write_text(orig, encoding="utf-8")
        c.write_text(comp, encoding="utf-8")
        return validate(o, c)


class TestSetextHeadingChanges(unittest.TestCase):
    def assertHeadingError(self, orig, comp):
        result = run_validate(orig, comp)
        self.assertTrue(any("Heading" in e for e in result.errors), result.errors)

    def test_renamed(self):
        self.assertHeadingError(DOC, DOC.replace("Configuration Options\n", "Config\n"))

    def test_deleted(self):
        self.assertHeadingError(DOC, DOC.replace("Rollback Steps\n--------------\n\n", ""))

    def test_underline_deleted(self):
        self.assertHeadingError(DOC, DOC.replace("--------------\n", ""))

    def test_merged_into_the_paragraph_above(self):
        self.assertHeadingError(DOC, DOC.replace("\n\nRollback", "\nRollback"))

    def test_reordered(self):
        self.assertHeadingError("A\n===\n\nB\n---\n", "B\n---\n\nA\n===\n")

    def test_reordered_against_an_atx_heading(self):
        self.assertHeadingError("A\n---\n\n## B\n", "## B\n\nA\n---\n")


class TestSetextHeadingsKept(unittest.TestCase):
    def assertClean(self, orig, comp):
        result = run_validate(orig, comp)
        self.assertEqual((result.errors, result.warnings), ([], []))

    def test_prose_compressed_around_headings(self):
        self.assertClean(DOC, DOC.replace("Set these options before you start the server.", "Set before start."))

    def test_converted_to_atx(self):
        comp = DOC.replace("Configuration Options\n=====================", "# Configuration Options")
        self.assertClean(DOC, comp.replace("Rollback Steps\n--------------", "## Rollback Steps"))

    def test_shorter_underline(self):
        self.assertClean(DOC, DOC.replace("=====================", "==="))

    def test_blank_line_between_headings_dropped(self):
        self.assertClean("A\n===\n\nB\n---\n\n# C\n\nD\n---\n", "A\n===\nB\n---\n# C\nD\n---\n")

    def test_blank_line_after_a_fence_or_comment_dropped(self):
        for block in ("```\nx\n```\n", "<!-- x -->\n"):
            with self.subTest(block):
                self.assertClean(block + "\nA\n===\n", block + "A\n===\n")


class TestNotSetextHeadings(unittest.TestCase):
    """Text above a `---` that the compressor must stay free to rewrite."""

    def test_text_can_be_rewritten(self):
        cases = {
            "thematic break": ("Some long prose here\n\n---\n", "Short prose\n\n---\n"),
            "list item": ("- a rather long item\n---\n", "- item\n---\n"),
            "ordered list item": ("1. a rather long item\n---\n", "1. item\n---\n"),
            "lazy list line": ("- item\nwith a long tail\n---\n", "- item\nwith tail\n---\n"),
            "list item paragraph": ("- item\n\n  a long tail\n---\n", "- item\n\n  tail\n---\n"),
            "blockquote": ("> a rather long quote\n---\n", "> quote\n---\n"),
            "lazy blockquote line": ("> quote\nwith a long tail\n---\n", "> quote\nwith tail\n---\n"),
            "table": ("a long name | b\n--- | ---\n1 | 2\n", "name | b\n--- | ---\n1 | 2\n"),
            "wrapped paragraph": ("Long prose that\nwraps a line\n---\n", "Prose\nwraps\n---\n"),
            "wrapped paragraph joined": ("Long prose that\nwraps a line\n---\n", "Prose wraps\n---\n"),
            "blank line added": ("Long prose that\nwraps a line\n---\n", "Prose wraps\n\n---\n"),
            "one-line sentence": ("This is a long sentence.\n---\n", "Short sentence\n---\n"),
        }
        for name, (orig, comp) in cases.items():
            with self.subTest(name):
                result = run_validate(orig, comp)
                self.assertTrue(result.is_valid, result.errors)

    def test_code_and_frontmatter_do_not_count(self):
        orig = (
            "---\nname: demo\n---\n\nTitle\n===\n\n```\nTitle\n===\n```\n\n"
            "    Other\n    ---\n\n# Real\n---\nSome long prose here\n"
        )
        result = run_validate(orig, orig.replace("Some long prose here", "Prose"))
        self.assertEqual((result.errors, result.warnings), ([], []))
        # The copy in the fence must not stand in for the deleted heading.
        result = run_validate(orig, orig.replace("Title\n===\n\n", "", 1))
        self.assertIn("Heading count mismatch: 3 vs 2, lost=['Title']", result.errors)


if __name__ == "__main__":
    unittest.main()
