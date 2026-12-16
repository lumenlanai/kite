"""G-Q6：读函数里写库才报；以写动词开头的显式写路径不算读函数。"""

import unittest

from scripts.guards.g_q_go_rules import scan_read_func_writes

WRITE = 'r, e := s.db.ExecContext(ctx, `UPDATE t SET a=1`)\n_ = r\nreturn e'


def hits(name: str) -> list[str]:
    text = "package relay\n\nfunc (s *store) " + name + "(ctx context.Context) error {\n" + WRITE + "\n}\n"
    return [key for key, _ in scan_read_func_writes("internal/relay/x.go", text)]


class ReadFuncWritesTest(unittest.TestCase):
    def test_read_named_functions_with_writes_are_reported(self):
        for name in ("GetTask", "ListSessions", "IsEnded", "ForOwner", "sessionsForOwner", "settingsGet"):
            with self.subTest(name=name):
                self.assertEqual(hits(name), [f"internal/relay/x.go::store.{name}"])

    def test_write_verb_names_are_explicit_write_paths(self):
        for name in ("ReopenTaskForContinue", "closeForUpgrade", "MarkReadForOwner", "archiveAccountFor"):
            with self.subTest(name=name):
                self.assertEqual(hits(name), [])

    def test_word_that_only_starts_like_a_verb_is_not_a_verb(self):
        self.assertEqual(hits("StorageEventForKey"), ["internal/relay/x.go::store.StorageEventForKey"])


if __name__ == "__main__":
    unittest.main()
