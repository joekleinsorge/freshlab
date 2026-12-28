"""Exercise failure aggregation, protected app availability and route selection."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[2] / "scripts/cluster-smoke-test"

class SmokeTest(unittest.TestCase):
    def run_check(self, failing=False, gateway_failing=False, wait_failed=False, outside_home=False, shop_api_failing=False):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            kubectl = root / "kubectl"
            kubectl.write_text("""#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
if args[0] == 'wait': sys.exit(1 if os.getenv('WAIT_FAILED') else 0)
if 'nodes' in args:
 data = [{'metadata':{'name':'metal1'},'status':{'conditions':[{'type':t,'status':'True' if t=='Ready' else 'False'} for t in ['Ready','DiskPressure','MemoryPressure','PIDPressure']]}}]
elif any(r in args for r in ['volumes.longhorn.io','replicas.longhorn.io','replicationsources.volsync.backube','snapshots.longhorn.io','engines.longhorn.io']):
 data = []
elif 'gateway.gateway.networking.k8s.io' in args:
 data = {'status': {'conditions': [{'type': 'Accepted', 'status': 'True'}, {'type': 'Programmed', 'status': 'False' if os.getenv('GATEWAY_FAIL') else 'True'}]}}
elif 'gateway.networking.k8s.io/gateway-name=freshlab' in args:
 data = [] if os.getenv('GATEWAY_FAIL') else [{'status': {'phase': 'Running', 'containerStatuses': [{'ready': True}]}}]
elif 'applications.argoproj.io' in args:
 data = [{'metadata': {'name':'app'}, 'status': {'health': {'status':'Progressing' if os.getenv('FAIL_CASE') else 'Healthy'}, 'sync': {'status':'Synced'}}}]
elif 'deployments,statefulsets,daemonsets' in args:
 data = [{'kind':'Deployment','metadata':{'namespace':'app','name':'app'},'spec':{'replicas':1},'status':{'readyReplicas':0 if os.getenv('FAIL_CASE') else 1}},
         {'kind':'Deployment','metadata':{'namespace':'tailscale','name':'subnet-router'},'spec':{'replicas':0},'status':{}}]
elif 'pvc' in args: data = []
else:
 hosts = ['*.kleinsorge.dev', 'app.kleinsorge.dev', 'argocd-mcp.kleinsorge.dev',
          'shop.kleinsorge.dev', 'shop-dev.kleinsorge.dev', 'shop-api.kleinsorge.dev', 'shop-api-dev.kleinsorge.dev']
 if os.getenv('OUTSIDE_HOME'): hosts += ['table.kleinsorge.dev', 'deploy.kleinsorge.dev']
 data = [{'spec': {'hostnames': hosts}}]
print(json.dumps(data if isinstance(data, dict) else {'items':data}))
""")
            curl = root / "curl"
            curl.write_text("""#!/usr/bin/env python3
import os, sys
from urllib.parse import urlsplit
url = urlsplit(sys.argv[-1])
if '*' in url.netloc: sys.exit(1)
if url.hostname in {'shop-api.kleinsorge.dev', 'shop-api-dev.kleinsorge.dev'}:
 print('200' if url.path == '/api/info' and not os.getenv('SHOP_API_FAIL') else '404', end='')
else:
 print('403' if os.getenv('OUTSIDE_HOME') and url.hostname in {'app.kleinsorge.dev', 'table.kleinsorge.dev', 'deploy.kleinsorge.dev'}
       else '401' if url.path == '/mcp' else '200', end='')
""")
            kubectl.chmod(0o755)
            curl.chmod(0o755)
            env = dict(os.environ, PATH=str(root) + os.pathsep + os.environ["PATH"])
            policy = root / "policy.json"
            policy.write_text(json.dumps({"expected_nodes":["metal1"],"volumes":[]}))
            env["FRESHLAB_HEALTH_POLICY"] = str(policy)
            if failing:
                env["FAIL_CASE"] = "1"
            if gateway_failing:
                env["GATEWAY_FAIL"] = "1"
            if outside_home:
                env["OUTSIDE_HOME"] = "1"
            if wait_failed:
                env["WAIT_FAILED"] = "1"
            if shop_api_failing:
                env["SHOP_API_FAIL"] = "1"
            return subprocess.run(["bash", str(SCRIPT)], env=env, text=True, capture_output=True)

    def test_timeout_keeps_failure_and_prints_current_condition(self):
        result = self.run_check(wait_failed=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("metal1\tTrue", result.stderr)
        self.assertIn("Checking https://app.kleinsorge.dev/", result.stdout)

    def test_healthy_and_disabled_workloads(self):
        result = self.run_check()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("argocd-mcp.kleinsorge.dev/mcp", result.stdout)
        self.assertNotIn("Checking https://*", result.stdout)

    def test_shop_probes_use_api_info_and_keep_storefront_roots(self):
        # The approved shop deployment links both API versions at /api/info and both storefronts at /.
        result = self.run_check()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        for suffix in ("", "-dev"):
            self.assertIn(f"Checking https://shop-api{suffix}.kleinsorge.dev/api/info ... 200", result.stdout)
            self.assertIn(f"Checking https://shop{suffix}.kleinsorge.dev/ ... 200", result.stdout)

    def test_shop_api_404_fails_smoke(self):
        result = self.run_check(shop_api_failing=True)
        self.assertNotEqual(result.returncode, 0)
        for suffix in ("", "-dev"):
            self.assertIn(f"Checking https://shop-api{suffix}.kleinsorge.dev/api/info ... failed (404)", result.stdout)
        self.assertIn("2 health check(s) failed", result.stderr)

    def test_app_failure_does_not_skip_endpoints(self):
        result = self.run_check(True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Unavailable workloads", result.stderr)
        self.assertIn("Checking https://app.kleinsorge.dev/", result.stdout)
        self.assertIn("2 health check(s) failed", result.stderr)

    def test_gateway_failure_is_reported(self):
        result = self.run_check(gateway_failing=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Shared gateway is not Accepted and Programmed", result.stderr)
        self.assertIn("Shared gateway has no Ready generated pod", result.stderr)

    def test_home_only_host_may_answer_403_from_outside_the_home_network(self):
        # The home-only Long Table and rollout portal hosts answer 403 to the CI runner, and only those hosts may.
        result = self.run_check(outside_home=True)
        self.assertIn("Checking https://table.kleinsorge.dev/ ... 403", result.stdout)
        self.assertIn("Checking https://deploy.kleinsorge.dev/ ... 403", result.stdout)
        self.assertIn("Checking https://app.kleinsorge.dev/ ... failed (403)", result.stdout)
        self.assertIn("1 health check(s) failed", result.stderr)

if __name__ == "__main__":
    unittest.main()
