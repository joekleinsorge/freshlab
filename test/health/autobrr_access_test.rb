require "ipaddr"
require "minitest/autorun"
require "open3"
require "yaml"

class AutobrrAccessTest < Minitest::Test
  def self.render(*command)
    output, status = Open3.capture2(*command)
    raise "Render failed: #{command.join(' ')}" unless status.success?

    YAML.load_stream(output).compact
  end

  APP = render("kubectl", "kustomize", "apps/autobrr")
  POLICIES = render("helm", "template", "policy", "system/policy", "-n", "policy")
  GATEWAY = render("helm", "template", "istio-system", "system/istio-system", "-n", "istio-system")

  def find(resources, kind, name)
    resources.find { |resource| resource["kind"] == kind && resource.dig("metadata", "name") == name }
  end

  # The approved staged repair retains the peer guard until the gateway restrictions are proven.
  def test_gateway_restrictions_do_not_change_the_application_peer_guard
    deployment = find(APP, "Deployment", "autobrr")
    env = deployment.dig("spec", "template", "spec", "containers", 0, "env")
    assert_equal "10.244.0.0/16", env.find { |entry| entry["name"] == "AUTOBRR__AUTH_ALLOWED_PEER_CIDRS" }.fetch("value")
  end

  def test_household_gateway_policy_denies_other_sources_for_autobrr_only
    policy = find(GATEWAY, "AuthorizationPolicy", "autobrr-home-only")
    values = YAML.load_file("system/istio-system/values.yaml")
    assert_equal "DENY", policy.dig("spec", "action")
    assert_equal({"gateway.networking.k8s.io/gateway-name" => "freshlab"}, policy.dig("spec", "selector", "matchLabels"))
    assert_equal [{"from" => [{"source" => {"notIpBlocks" => [values.fetch("longTableHomeCIDR")]}}],
                   "to" => [{"operation" => {"hosts" => ["autobrr.kleinsorge.dev"]}}]}], policy.dig("spec", "rules")
    home = IPAddr.new(policy.dig("spec", "rules", 0, "from", 0, "source", "notIpBlocks", 0))
    assert home.include?(IPAddr.new("192.168.1.101")), "The documented household range must include a household node"
    refute home.include?(IPAddr.new("10.0.2.34")), "The observed gateway pod address is not a household source"
  end

  def test_only_gateway_and_existing_node_probe_policies_admit_autobrr
    deployment = find(APP, "Deployment", "autobrr")
    labels = deployment.dig("spec", "template", "metadata", "labels")
    app_policies = APP.select { |r| r["kind"] == "NetworkPolicy" && r.dig("metadata", "namespace") == "autobrr" }
    shared_policies = POLICIES.select { |r| r["kind"] == "NetworkPolicy" && r.dig("metadata", "namespace") == "autobrr" }
    assert_empty shared_policies, "The shared policy's additive grants must not apply to Autobrr"
    assert_equal %w[allow-gateway-ingress allow-node-health-probes], app_policies.map { |r| r.dig("metadata", "name") }.sort

    gateway = find(app_policies, "NetworkPolicy", "allow-gateway-ingress")
    assert gateway.dig("spec", "podSelector", "matchLabels").all? { |key, value| labels[key] == value }
    assert_equal [{"from" => [{"namespaceSelector" => {"matchLabels" => {"kubernetes.io/metadata.name" => "istio-system"}},
                                "podSelector" => {"matchLabels" => {"gateway.networking.k8s.io/gateway-name" => "freshlab"}}}],
                   "ports" => [{"protocol" => "TCP", "port" => 7474}]}], gateway.dig("spec", "ingress")
    probe = find(app_policies, "NetworkPolicy", "allow-node-health-probes")
    assert_equal({}, probe.dig("spec", "podSelector"))
    assert_equal [{"protocol" => "TCP", "port" => 7474}], probe.dig("spec", "ingress", 0, "ports")
    assert_equal %w[192.168.1.100/32 192.168.1.101/32 192.168.1.102/32 192.168.1.103/32],
                 probe.dig("spec", "ingress", 0, "from").map { |source| source.dig("ipBlock", "cidr") }
  end
end
