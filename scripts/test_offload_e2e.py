import io
import json
import os
import sys
import unittest
from unittest.mock import patch

import offload_e2e as lab


class OffloadLabTest(unittest.TestCase):
    def test_parallel_contract(self):
        sha = "a" * 40
        changed = "b" * 40
        args = ["probe", "--repo", "team/example", "--sha", sha, "--changed", changed]
        env = dict.fromkeys(("ACC_API_URL", "ACC_SESSION", "ACC_TOKEN", "ACC_PROJECT_ID",
                             "ACC_ORG_ID", "ACC_IMAGE_DIGEST"), "fixture")
        env["ACC_OFFLOAD_LAB"] = "approved"
        decisions = iter(["miss"] + ["subscribe"] * 7 + ["hit"])

        def fixture(_, revision, action, reuse):
            job = action if not reuse else revision
            return dict(success=True, digest="digest", job=job,
                        decision=next(decisions) if reuse and revision == sha else "miss" if reuse else "off")

        with patch.dict(os.environ, env, clear=True), patch.object(sys, "argv", args), \
                patch.object(lab.subprocess, "check_output", return_value=b"file\0"), \
                patch.object(lab, "run", side_effect=fixture), patch.object(sys, "stdout", io.StringIO()) as out:
            self.assertEqual(lab.main(), 0)
            report = json.loads(out.getvalue())
            self.assertEqual({r["job"] for r in report["parallel"]}, {sha})
            self.assertEqual(len(report["parallel"]), 8)


if __name__ == "__main__":
    unittest.main()
