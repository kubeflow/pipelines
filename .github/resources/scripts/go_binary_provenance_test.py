"""Keep native Go source identity in first-party release binaries."""

from pathlib import Path
import shlex
import unittest

ROOT = Path(__file__).resolve().parents[3]
BUILDS = {
    'backend/Dockerfile': ('./backend/src/apiserver',
                           './backend/src/agent/credentialrotation/cmd'),
    'backend/Dockerfile.cacheserver': ('./backend/src/cache',),
    'backend/Dockerfile.driver': ('./backend/src/v2/cmd/driver',),
    'backend/Dockerfile.launcher': ('./backend/src/v2/cmd/launcher-v2',),
    'backend/Dockerfile.persistenceagent': ('./backend/src/agent/persistence',),
    'backend/Dockerfile.scheduledworkflow':
        ('./backend/src/crd/controller/scheduledworkflow',),
    'backend/Dockerfile.viewercontroller':
        ('./backend/src/crd/controller/viewer',),
}


class GoBinaryProvenanceTest(unittest.TestCase):

    def test_builds_preserve_native_package_and_vcs_identity(self) -> None:
        for dockerfile, packages in BUILDS.items():
            with self.subTest(dockerfile=dockerfile):
                builds = [
                    line for line in (ROOT /
                                      dockerfile).read_text().splitlines()
                    if line.startswith('RUN ') and 'go build ' in line
                ]
                commands = [shlex.split(build) for build in builds]
                self.assertCountEqual([command[-1] for command in commands],
                                      packages)
                for build, command in zip(builds, commands):
                    package = command[-1]
                    with self.subTest(package=package):
                        self.assertIn('-buildvcs=true', command)
                        self.assertIn('-mod=readonly', command)
                        self.assertTrue((ROOT / package).is_dir())
                        self.assertNotIn('*.go', build)
                        self.assertNotIn('runtime/debug.modinfo', build)


if __name__ == '__main__':
    unittest.main()
