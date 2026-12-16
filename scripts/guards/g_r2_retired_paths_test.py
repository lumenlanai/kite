"""G-R2：网页接口客户端里的后端接口路径不算页面地址，路由写法照常拦。"""

import unittest

from scripts.guards.g_r2_retired_paths import scan_text

API = "web/src/api/sample.ts"


def literals(text: str, rel: str = API, scope: str = "web-api") -> list[str]:
    return [key.split("::", 1)[1] for key, _ in scan_text(rel, text, scope)]


class RetiredPathsTest(unittest.TestCase):
    def test_backend_endpoints_in_api_client_are_not_pages(self):
        text = "\n".join([
            "  if (how === 'reject') return { path: `/authz/pending/${id}/reject` }",
            "const enrollPath = (id: string) => `${config.apiBase}/machines/enroll-requests/${id}`",
            "  await call(`/machines/${encodeURIComponent(machineId)}/purposes`, { method: 'PUT' })",
        ])
        self.assertEqual(literals(text), [])

    def test_route_navigation_in_api_client_still_fails(self):
        for line in (
            "  .then(() => router.push('/fleet'))",
            "  return { productRoute: '/machines?id=1' }",
            "  window.open('/authz', '_blank')",
            "  location.href = '/audit'",
        ):
            with self.subTest(line=line):
                self.assertEqual(len(literals(line)), 1)

    def test_page_code_outside_api_client_is_unchanged(self):
        self.assertEqual(literals("const target = { path: '/fleet' }", "web/src/views/X.vue", "web"), ["/fleet"])


if __name__ == "__main__":
    unittest.main()
