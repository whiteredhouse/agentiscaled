import tempfile
import unittest
from pathlib import Path

from lifecycle import node_socket


class NodeSocketTest(unittest.TestCase):
    # An upgrade pair runs a release that serves agentmesh.sock and then one
    # that serves mesh.sock in the same data directory.
    def test_takes_the_current_name_once_it_exists(self):
        with tempfile.TemporaryDirectory() as tmp:
            data = Path(tmp)
            self.assertEqual(node_socket(data), data / "agentmesh.sock")
            (data / "agentmesh.sock").touch()
            self.assertEqual(node_socket(data), data / "agentmesh.sock")
            (data / "mesh.sock").touch()
            self.assertEqual(node_socket(data), data / "mesh.sock")


if __name__ == "__main__":
    unittest.main()
