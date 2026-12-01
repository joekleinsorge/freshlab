require "yaml"
require "open3"

def render(path)
  output, status = Open3.capture2("helm", "template", File.basename(path), path, "-n", File.basename(path))
  raise "Render failed: #{path}" unless status.success?
  YAML.load_stream(output).compact
end

def check(condition, message)
  raise message unless condition
end

routes = render("system/istio-system")
frigate_resources = render("apps/frigate")
frigate_configmap = frigate_resources.find { |d| d["kind"] == "ConfigMap" && d.dig("data", "config.yml") }
frigate_config = YAML.safe_load(frigate_configmap.fetch("data").fetch("config.yml"))
frigate_config.fetch("cameras").each do |name, camera|
  check(camera.fetch("detect", {}).fetch("enabled", frigate_config.dig("detect", "enabled")) == true,
        "Frigate #{name} must explicitly enable object detection; Frigate 0.18 defaults it off")
end
values = YAML.load_file("system/istio-system/values.yaml")
bootstrap_namespaces = YAML.load_stream(File.read("freshlab-secrets/namespaces.yaml")).compact
gateway = routes.find { |d| d["kind"] == "Gateway" && d.dig("metadata", "name") == "freshlab" }
check(gateway, "Shared public Gateway is missing")
check(gateway.dig("metadata", "annotations", "external-dns.kubernetes.io/target") == values["publicGatewayAddress"],
      "Shared Gateway DNS target must match publicGatewayAddress")
check(gateway.dig("spec", "infrastructure", "parametersRef") == {
        "group" => "", "kind" => "ConfigMap", "name" => "freshlab-gateway-infrastructure"
      }, "Shared Gateway must reference its scheduling overlay")
gateway_infrastructure = routes.find { |d| d["kind"] == "ConfigMap" && d.dig("metadata", "name") == "freshlab-gateway-infrastructure" }
check(gateway_infrastructure, "Shared Gateway scheduling overlay is missing")
gateway_deployment = YAML.safe_load(gateway_infrastructure.dig("data", "deployment"))
check(gateway_deployment.dig("spec", "replicas") == 2,
      "Shared Gateway must keep two replicas for node and rollout availability")
check(gateway_deployment.dig("spec", "template", "spec", "priorityClassName") == "freshlab-public-gateway",
      "Shared Gateway must retain its dedicated priority class")
gateway_toleration = gateway_deployment.dig("spec", "template", "spec", "tolerations")&.find do |toleration|
  toleration == {
    "key" => "freshlab.io/network-speed", "operator" => "Equal", "value" => "100m", "effect" => "NoSchedule"
  }
end
check(gateway_toleration, "Shared Gateway must tolerate the low-bandwidth node during capacity pressure")
gateway_anti_affinity = gateway_deployment.dig("spec", "template", "spec", "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution")
check(gateway_anti_affinity&.any? { |term|
  term["topologyKey"] == "kubernetes.io/hostname" &&
    term.dig("labelSelector", "matchLabels", "gateway.networking.k8s.io/gateway-name") == "freshlab"
}, "Shared Gateway replicas must be placed on separate nodes")
gateway_pdb = routes.find { |d| d["kind"] == "PodDisruptionBudget" && d.dig("metadata", "name") == "freshlab-public-gateway" }
check(gateway_pdb&.dig("spec", "minAvailable") == 1,
      "Shared Gateway must retain one replica during voluntary disruption")

argocd_resources = render("system/argocd")
redis_ha = argocd_resources.find { |d| d["kind"] == "StatefulSet" && d.dig("metadata", "name") == "argocd-redis-ha-server" }
check(redis_ha&.dig("spec", "replicas") == 3,
      "Argo CD Redis must keep three Sentinel-backed replicas")
check(redis_ha&.dig("spec", "volumeClaimTemplates")&.any? { |claim|
  claim.dig("spec", "storageClassName") == "longhorn"
}, "Argo CD Redis must retain durable Longhorn storage")
redis_ha_pdb = argocd_resources.find { |d| d["kind"] == "PodDisruptionBudget" && d.dig("metadata", "name") == "argocd-redis-ha-pdb" }
check(redis_ha_pdb&.dig("spec", "minAvailable") == 2,
      "Argo CD Redis must retain quorum during voluntary disruption")
redis_haproxy = argocd_resources.find { |d| d["kind"] == "Deployment" && d.dig("metadata", "name") == "argocd-redis-ha-haproxy" }
check(redis_haproxy&.dig("spec", "replicas") == 3,
      "Argo CD Redis proxy must remain available through a node failure")
redis_haproxy_pdb = argocd_resources.find { |d| d["kind"] == "PodDisruptionBudget" && d.dig("metadata", "name") == "argocd-redis-ha-haproxy-pdb" }
check(redis_haproxy_pdb&.dig("spec", "minAvailable") == 2,
      "Argo CD Redis proxy must retain two replicas during voluntary disruption")
%w[argocd-server argocd-argo-workflows-server].each do |service_name|
  name = "#{service_name}-gateway"
  managed_gateway = argocd_resources.find { |d| d["kind"] == "Gateway" && d.dig("metadata", "name") == name }
  check(managed_gateway&.dig("spec", "infrastructure", "parametersRef") == {
          "group" => "", "kind" => "ConfigMap", "name" => "#{name}-infrastructure"
        }, "#{name} must reference its availability overlay")
  infrastructure = argocd_resources.find { |d| d["kind"] == "ConfigMap" && d.dig("metadata", "name") == "#{name}-infrastructure" }
  deployment = infrastructure && YAML.safe_load(infrastructure.dig("data", "deployment"))
  check(deployment&.dig("spec", "replicas") == 2,
        "#{name} must keep two replicas for node failure availability")
  anti_affinity = deployment&.dig("spec", "template", "spec", "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution")
  check(anti_affinity&.any? { |term|
    term["topologyKey"] == "kubernetes.io/hostname" &&
      term.dig("labelSelector", "matchLabels", "gateway.networking.k8s.io/gateway-name") == name
  }, "#{name} replicas must be placed on separate nodes")
  pdb = argocd_resources.find { |d| d["kind"] == "PodDisruptionBudget" && d.dig("metadata", "name") == name }
  check(pdb&.dig("spec", "minAvailable") == 1,
        "#{name} must retain one replica during voluntary disruption")
end

root_applicationset = argocd_resources.find { |d| d["kind"] == "ApplicationSet" && d.dig("metadata", "name") == "root" }
check(root_applicationset&.dig("spec", "syncPolicy", "applicationsSync") == "sync",
      "ApplicationSet must synchronize the full application lifecycle")
check(root_applicationset&.dig("spec", "syncPolicy", "preserveResourcesOnDeletion") == true,
      "Retired application resources must remain recoverable until explicitly removed")
namespace_option = root_applicationset.dig("spec", "template", "spec", "syncPolicy", "syncOptions").first
check(namespace_option.include?('eq .path.basename "remind"') && namespace_option.include?("CreateNamespace=false"),
      "Remind must use its SOPS-owned namespace without requesting forbidden Namespace creation")

values.fetch("appRoutes").each do |route|
  next if route["createNamespace"] == false

  namespace = routes.find { |d| d["kind"] == "Namespace" && d["metadata"]["name"] == route["namespace"] }
  bootstrap = bootstrap_namespaces.find { |d| d["metadata"]["name"] == route["namespace"] }
  if values.fetch("externallyManagedNamespaces", []).include?(route["namespace"])
    check(namespace.nil?, "#{route['namespace']} must have one Namespace owner")
    check(bootstrap, "Missing bootstrap namespace management: #{route['namespace']}")
  else
    check(namespace, "Missing namespace management: #{route['namespace']}")
    expected = values["privilegedNamespaces"].include?(route["namespace"]) ? "privileged" : "baseline"
    check(namespace["metadata"]["labels"]["pod-security.kubernetes.io/enforce"] == expected,
          "Incorrect admission policy: #{route['namespace']}")
    if bootstrap
    (bootstrap["metadata"]["labels"] || {}).each do |key, value|
      desired = namespace["metadata"]["labels"][key]
      check(desired.nil? || desired == value, "Conflicting namespace owners: #{route['namespace']}/#{key}")
    end
    end
  end
  if route["protected"] || route["retired"]
    check(!routes.any? { |d| d["kind"] == "HTTPRoute" && d["metadata"]["namespace"] == route["namespace"] },
          "Protected app has a route bypassing authentication")
  end
end

argo = render("system/argocd")
appsets = argo.select { |d| d["kind"] == "ApplicationSet" }
check(!appsets.empty?, "No ApplicationSets rendered")
appsets.each do |appset|
  ignores = appset.dig("spec", "template", "spec", "ignoreDifferences") || []
  ignores.select { |r| r["kind"] == "Namespace" }.each do |rule|
    check(!(rule["jqPathExpressions"] || []).include?(".metadata.labels"),
          "Argo must reconcile namespace security and mesh labels")
  end
end
executor = argo.find { |d| d["kind"] == "Role" && d["metadata"]["name"] == "freshlab-workflow-executor" }
check(executor && executor["rules"] == [{"apiGroups"=>["argoproj.io"], "resources"=>["workflowtaskresults"], "verbs"=>["create", "patch"]}],
      "Workflow executor must have only namespace-scoped result permissions")
config = argo.find { |d| d["kind"] == "ConfigMap" && d["metadata"]["name"].end_with?("workflow-controller-configmap") }
check(YAML.safe_load(config["data"]["config"]).dig("workflowDefaults", "spec", "serviceAccountName") == "freshlab-workflow-executor",
      "Workflows without an explicit account need the executor default")

%w[apps/hajimari apps/kube-ops-view apps/librespeed platform/dex platform/grafana apps/frigate].each do |path|
  check(render(path).none? { |d| d["kind"] == "Ingress" }, "#{path} reintroduces obsolete Ingress")
end
%w[apps/budget apps/excalidraw platform/authelia].each do |path|
  Dir.glob("#{path}/*.yaml").each do |file|
    check(YAML.load_stream(File.read(file)).compact.none? { |d| d["kind"] == "Ingress" }, "#{file} reintroduces obsolete Ingress")
  end
end
kindle_services = YAML.load_stream(File.read("apps/kindle-weather/svc.yaml")).compact
kindle_active = kindle_services.find { |d| d.dig("metadata", "name") == "kindle-weather-service" }
kindle_preview = kindle_services.find { |d| d.dig("metadata", "name") == "kindle-weather-preview" }
check(kindle_active&.dig("spec", "type") == "NodePort" &&
      kindle_active.dig("spec", "ports") == [{"name" => "http", "protocol" => "TCP", "port" => 80, "targetPort" => 8080, "nodePort" => 30080}],
      "Legacy Kindle LAN HTTP must remain available on NodePort 30080")
check(kindle_preview&.dig("spec", "type") == "ClusterIP",
      "Kindle preview must remain private")
[kindle_active, kindle_preview].each do |service|
  check(service.dig("spec", "selector") == {"app" => "kindle-weather"},
        "Kindle Service selectors must let Rollouts manage the active revision")
end
kindle_rollout = YAML.load_stream(File.read("apps/kindle-weather/deployment.yaml")).compact.first
check(kindle_rollout.dig("spec", "strategy", "blueGreen", "activeService") == "kindle-weather-service" &&
      kindle_rollout.dig("spec", "strategy", "blueGreen", "previewService") == "kindle-weather-preview",
      "Kindle HTTP and HTTPS must follow the same blue-green active Service")
kindle_lan = YAML.load_file("apps/kindle-weather/lan-http-policy.yaml")
check(kindle_lan.dig("spec", "podSelector", "matchLabels") == {"app" => "kindle-weather"} &&
      kindle_lan.dig("spec", "ingress") == [{"from" => [{"ipBlock" => {"cidr" => "192.168.1.0/24"}}], "ports" => [{"protocol" => "TCP", "port" => 8080}]}],
      "Kindle plain HTTP policy must allow only the LAN subnet on the app port")
kindle_route = routes.find { |d| d["kind"] == "HTTPRoute" && d.dig("metadata", "name") == "kindle-weather" }
check(kindle_route&.dig("spec", "parentRefs")&.all? { |parent| parent["sectionName"] == "https" } &&
      kindle_route.dig("spec", "rules", 0, "backendRefs", 0, "name") == "kindle-weather-service",
      "Kindle public routing must retain HTTPS on the active Service")

puts "Health configuration regression checks passed."

remind = YAML.load_file("apps/remind/deployment.yaml")
remind_app = remind.dig("spec", "template", "spec", "containers").find { |c| c["name"] == "remind" }
%w[readinessProbe livenessProbe startupProbe].each do |probe|
  check(remind_app.dig(probe, "httpGet", "port") == 4180,
        "Remind probes must use the numeric proxy port; named ports are container-scoped")
end

manual_backup_ignore = root_applicationset.dig("spec", "template", "spec", "ignoreDifferences").find do |rule|
  rule["group"] == "volsync.backube" && rule["kind"] == "ReplicationSource"
end
check(manual_backup_ignore && manual_backup_ignore["jsonPointers"] == ["/spec/trigger/manual"],
      "Preserve only operational backup triggers; schedules and pause state must remain reconciled")

# Retirement must stop workloads without dropping their data or namespace owner.
retired_names = %w[freshrss uptime-kuma]
retained_claims = {
  "freshrss" => ["freshrss-pvc", "2Gi"],
  "uptime-kuma" => ["uptime-kuma-data", "2Gi"]
}
backup_values = YAML.load_file("system/volsync-system/values.yaml", aliases: true)
reliability = YAML.load_file("docs/operations/reliability-policy.json")
retired_names.each do |name|
  output, status = Open3.capture2("kubectl", "kustomize", "apps/#{name}")
  check(status.success?, "Cannot render retired app #{name}")
  resources = YAML.load_stream(output).compact
  check(resources.all? { |d| %w[ConfigMap PersistentVolumeClaim].include?(d["kind"]) },
        "Retired app #{name} must not render serving workloads or Services")
  check(values.fetch("appRoutes").any? { |r| r["namespace"] == name && r["retired"] },
        "Retired app #{name} must retain namespace ownership without routing")
  check(routes.none? { |d| d["kind"] == "HTTPRoute" && d.dig("metadata", "namespace") == name },
        "Retired app #{name} still has a public route")
  next unless retained_claims.key?(name)

  claim_name, capacity = retained_claims.fetch(name)
  claim = resources.find { |d| d["kind"] == "PersistentVolumeClaim" }
  check(claim&.dig("metadata", "name") == claim_name &&
        claim.dig("spec", "resources", "requests", "storage") == capacity &&
        claim.dig("spec", "storageClassName") == "longhorn",
        "Retirement must preserve the existing #{name} claim identity, capacity, and storage class")
  check(claim.dig("metadata", "annotations", "argocd.argoproj.io/sync-options") == "Prune=false,Delete=false",
        "Retired #{name} data must be protected from Application deletion and pruning")
  check(backup_values.dig("backups", "volumes").any? { |v| v["namespace"] == name && v["paused"] },
        "Retired #{name} backup source must remain paused and recoverable")
  check(reliability.fetch("volumes").none? { |v| v["namespace"] == name },
        "Retired #{name} must not generate active backup-age failures")
end
puts "Application retirement safety checks passed."

demo_rollout = YAML.load_stream(File.read("apps/rollout-demo/app.yaml")).compact.find do |resource|
  resource["kind"] == "Rollout" && resource.dig("metadata", "name") == "rollout-demo"
end
demo_route = YAML.load_stream(File.read("apps/rollout-demo/app.yaml")).compact.find do |resource|
  resource["kind"] == "HTTPRoute" && resource.dig("metadata", "name") == "rollout-demo"
end
check(demo_rollout&.dig("spec", "strategy", "canary", "trafficRouting", "plugins", "argoproj-labs/gatewayAPI", "httpRoute") == "rollout-demo",
      "Rollout demo must delegate HTTPRoute weighting to the Gateway API traffic router")
check(demo_route&.dig("spec", "parentRefs", 0, "name") == "freshlab" &&
      demo_route.dig("spec", "parentRefs", 0, "namespace") == "istio-system" &&
      demo_route.dig("spec", "hostnames") == ["rollout-demo.kleinsorge.dev"],
      "Rollout demo must use Freshlab's Istio Gateway and public hostname")
check(demo_route.dig("metadata", "annotations", "external-dns.kubernetes.io/hostname") == "rollout-demo.kleinsorge.dev",
      "Rollout demo hostname must be discoverable by ExternalDNS")
weights = demo_route.dig("spec", "rules", 0, "backendRefs").to_h { |ref| [ref["name"], ref["weight"]] }
check(weights == {"rollout-demo-stable" => 100, "rollout-demo-canary" => 0},
      "Rollout demo route must start with all traffic on stable")
demo_steps = demo_rollout.dig("spec", "strategy", "canary", "steps")
check(demo_steps.filter_map { |step| step["setWeight"] } == [10, 50, 90, 100] &&
      demo_steps.select { |step| step["pause"] }.all? { |step| step["pause"] == {} } &&
      demo_steps.count { |step| step["pause"] } == 3,
      "Rollout demo must expose visible weighted canary stages")
check(demo_rollout.dig("spec", "progressDeadlineAbort") == true,
      "Rollout demo must abort automatically if a revision stalls")
check(demo_rollout.dig("spec", "template", "spec", "containers", 0, "image").include?("@sha256:"),
      "Rollout demo image must be pinned by digest")
demo_route_config = values.fetch("appRoutes").find { |route| route["namespace"] == "rollout-demo" }
check(demo_route_config&.dig("customRoute") == true && demo_route_config["hostname"] == "rollout-demo.kleinsorge.dev",
      "Istio app route configuration must preserve the rollout-managed HTTPRoute hostname")
check(routes.none? { |resource| resource["kind"] == "HTTPRoute" && resource.dig("metadata", "name") == "rollout-demo" },
      "Istio route chart must leave the Rollout demo HTTPRoute under application ownership")
rbac_role = YAML.load_stream(File.read("apps/rollout-demo/app.yaml")).compact.find do |resource|
  resource["kind"] == "Role" && resource.dig("metadata", "name") == "rollout-demo-traffic-router"
end
check(rbac_role&.dig("rules")&.any? { |rule| rule["apiGroups"] == ["gateway.networking.k8s.io"] && rule["resources"] == ["httproutes"] && rule["resourceNames"] == ["rollout-demo"] },
      "Rollout demo traffic router RBAC must be limited to its HTTPRoute")
check(rbac_role&.dig("rules")&.any? { |rule| rule["apiGroups"] == [""] && rule["resources"] == ["services"] && rule["resourceNames"].sort == %w[rollout-demo-canary rollout-demo-stable] },
      "Rollout demo traffic router RBAC must be limited to its Services")
rollout_app_ignore = root_applicationset.dig("spec", "template", "spec", "ignoreDifferences").find do |rule|
  rule["group"] == "gateway.networking.k8s.io" && rule["kind"] == "HTTPRoute" && rule["name"] == "rollout-demo"
end
check(rollout_app_ignore&.dig("jqPathExpressions") == [".spec.rules[]?.backendRefs[]?.weight"],
      "Only the Rollout demo route weights should be ignored by Argo CD")
puts "Istio weighted rollout demo checks passed."
