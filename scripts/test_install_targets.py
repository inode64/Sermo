#!/usr/bin/env python3
"""Tests for the init systems that make install writes."""

from __future__ import annotations

import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent


def install_commands(*variables: str) -> str:
    """Return the commands of make install without running them."""
    # The flags of the make that runs these tests are not for this one.
    env = {name: value for name, value in os.environ.items() if not name.startswith("MAKE")}
    result = subprocess.run(
        ["make", "--dry-run", "install", *variables],
        cwd=ROOT,
        env=env,
        check=True,
        capture_output=True,
        text=True,
        timeout=60,
    )
    return result.stdout


class InstallTargetsTest(unittest.TestCase):
    """The OpenRC script breaks systemctl enable on Debian and Ubuntu."""

    def test_direct_install_without_openrc(self) -> None:
        commands = install_commands("DESTDIR=", "OPENRC_RUN=/nonexistent/openrc-run")
        self.assertIn("packaging/systemd/sermod.service", commands)
        self.assertNotIn("packaging/openrc/sermod", commands)

    def test_direct_install_with_openrc(self) -> None:
        with tempfile.NamedTemporaryFile() as openrc_run:
            commands = install_commands("DESTDIR=", f"OPENRC_RUN={openrc_run.name}")
        self.assertIn("packaging/openrc/sermod", commands)

    def test_staged_install_has_both(self) -> None:
        commands = install_commands("DESTDIR=/nonexistent/stage", "OPENRC_RUN=/nonexistent/openrc-run")
        self.assertIn("packaging/systemd/sermod.service", commands)
        self.assertIn("packaging/openrc/sermod", commands)


if __name__ == "__main__":
    unittest.main()
