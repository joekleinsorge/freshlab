"""metal1 keeps its etcd vote with no apps and no Longhorn copies, as the operator chose (ADR 0004)."""
from pathlib import Path
import runpy
import unittest

ROOT = Path(__file__).resolve().parents[2]
assess_vote_only_nodes = runpy.run_path(str(ROOT / 'scripts/check-cluster-state.py'))['assess_vote_only_nodes']
JELLYFIN_VOLUME = 'pvc-03b3d157-5e25-4ee6-bdb2-546ac54c730a'


def pod(namespace, name, kind, node='metal1', phase='Running'):
    return {'metadata': {'namespace': namespace, 'name': name,
                         'ownerReferences': [{'kind': kind, 'name': name}]},
            'spec': {'nodeName': node}, 'status': {'phase': phase}}


class VoteOnlyNodeTest(unittest.TestCase):
    def setUp(self):
        # metal1 on 2026-12-28 after its copies and apps moved: cordoned, with
        # only per-node agents, its kube-vip static pod and the instance manager.
        self.policy = {'vote_only_nodes': ['metal1']}
        self.state = {
            'nodes': [{'metadata': {'name': 'metal1'}, 'spec': {'unschedulable': True}},
                      {'metadata': {'name': 'metal2'}, 'spec': {}}],
            'volumes.longhorn.io': [
                {'metadata': {'name': JELLYFIN_VOLUME},
                 'status': {'kubernetesStatus': {'namespace': 'jellyfin', 'pvcName': 'jellyfin-config'}}}],
            'replicas.longhorn.io': [
                {'metadata': {'name': f'{JELLYFIN_VOLUME}-r-62cfe492'},
                 'spec': {'volumeName': JELLYFIN_VOLUME, 'nodeID': 'metal3'}}],
            'pods': [pod('kube-system', 'cilium-qhlks', 'DaemonSet'),
                     pod('kube-system', 'kube-vip-metal1', 'Node'),
                     pod('longhorn', 'instance-manager-931a32fdf6206b99dc046ce785fc18de', 'InstanceManager'),
                     pod('argocd', 'argocd-redis-ha-server-0', 'StatefulSet', node='metal2')]}

    def failures(self):
        return assess_vote_only_nodes(self.state, self.policy)

    def test_agents_static_pods_and_instance_manager_pass(self):
        self.assertEqual(self.failures(), [])

    def test_an_app_pod_on_the_node_fails(self):
        self.state['pods'].append(pod('argocd', 'argocd-redis-ha-server-2', 'StatefulSet'))
        self.assertEqual(self.failures(),
                         ['Node metal1 is vote-only but runs pods: argocd/argocd-redis-ha-server-2'])

    def test_a_finished_pod_is_not_an_app(self):
        self.state['pods'].append(pod('jellyfin', 'volsync-src-jellyfin-config-c9ccw', 'Job', phase='Succeeded'))
        self.assertEqual(self.failures(), [])

    def test_a_storage_copy_on_the_node_fails(self):
        self.state['replicas.longhorn.io'].append(
            {'metadata': {'name': f'{JELLYFIN_VOLUME}-r-8f5a0c11'},
             'spec': {'volumeName': JELLYFIN_VOLUME, 'nodeID': 'metal1'}})
        self.assertEqual(self.failures(),
                         ['Node metal1 is vote-only but holds Longhorn copies: jellyfin/jellyfin-config'])

    def test_an_uncordoned_node_fails(self):
        self.state['nodes'][0]['spec'] = {}
        self.assertEqual(self.failures(), ['Node metal1 is vote-only but accepts new pods; cordon it'])


if __name__ == '__main__':
    unittest.main()
