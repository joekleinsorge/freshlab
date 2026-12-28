require_relative "../../scripts/render-manifests"

# The Grafana upgrade must remove Secret reads without breaking discovery, reload, or Dex.
chart = ARGV.fetch(0, "platform/grafana")
namespace = "grafana"
resources = documents(command("helm", "template", "grafana", chart, "-n", namespace))
pod = resources.find { |doc| doc["kind"] == "Deployment" }.dig("spec", "template", "spec")
account = pod.fetch("serviceAccountName")

bindings = resources.select do |doc|
  %w[RoleBinding ClusterRoleBinding].include?(doc["kind"]) && doc.fetch("subjects", []).any? do |subject|
    subject.values_at("kind", "name", "namespace") == ["ServiceAccount", account, namespace]
  end
end
raise "Expected only a ClusterRoleBinding for Grafana" unless bindings.map { |doc| doc["kind"] } == ["ClusterRoleBinding"]
role_name = bindings.first.dig("roleRef", "name")
role = resources.find { |doc| doc["kind"] == "ClusterRole" && doc.dig("metadata", "name") == role_name }
rules = [{"apiGroups" => [""], "resources" => ["configmaps"], "verbs" => %w[get list watch]}]
raise "Grafana must only read ConfigMaps" unless role&.fetch("rules") == rules

containers = pod.fetch("containers").to_h do |container|
  [container.fetch("name"), container.fetch("env").to_h { |env| [env.fetch("name"), env] }]
end
{
  "grafana-sc-dashboard" => ["ALL", "grafana_dashboard", "dashboards"],
  "grafana-sc-datasources" => [namespace, "grafana_datasource", "datasources"]
}.each do |name, (scope, label, provisioning_type)|
  env = containers.fetch(name)
  watch = env.values_at("METHOD", "RESOURCE", "NAMESPACE", "LABEL").map { |entry| entry.fetch("value") }
  raise "#{name} must watch labelled ConfigMaps in #{scope}" unless watch == ["WATCH", "configmap", scope, label]

  reload_url = "http://localhost:3000/api/admin/provisioning/#{provisioning_type}/reload"
  password = env.dig("GRAFANA_API_PASSWORD", "valueFrom", "secretKeyRef")
  unless env.dig("RELOAD_URL", "value") == reload_url && env.dig("SCRIPT", "value") && password
    raise "#{name} must reload through the local hook using a Secret reference"
  end
end

client_secret = containers.fetch("grafana").dig("GF_AUTH_GENERIC_OAUTH_CLIENT_SECRET", "valueFrom", "secretKeyRef")
unless client_secret == {"name" => "grafana-secrets", "key" => "GRAFANA_SSO_CLIENT_SECRET"}
  raise "Dex must use the existing Secret key for the OAuth client secret"
end

puts "Grafana render: ConfigMap-only RBAC, dashboard and datasource watches, local reload hooks, and Dex Secret reference verified."

# The cold-start incident requires a pod with a fresh SQLite database to become Ready without a probe-induced restart.
grafana = pod.fetch("containers").find { |container| container.fetch("name") == "grafana" }
startup = grafana.fetch("startupProbe", {})
unless startup["httpGet"] == {"path" => "/healthz", "port" => "grafana"} &&
       startup.fetch("periodSeconds", 0) * startup.fetch("failureThreshold", 0) == 20 * 60
  raise "Grafana must give the HTTP listener a 20-minute startup probe budget before liveness can restart it"
end
unless grafana.dig("readinessProbe", "httpGet") == {"path" => "/api/health", "port" => "grafana"}
  raise "Grafana must check database health before becoming Ready"
end

puts "Grafana render: bounded startup probe and database-aware readiness verified."
