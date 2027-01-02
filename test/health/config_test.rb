require "yaml"
require "open3"
require "json"
require "digest"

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

record = frigate_config.fetch("record")
check((record.keys & %w[events retain]).empty?,
      "Frigate must use the 0.18 recording schema; legacy events and retain can misstate effective retention")

# Rates measured on frigate-media-interim-replicated, 2026-12-22 to 12-24. The
# back camera reports motion in every segment, so motion retention is close to
# continuous recording. The alert compares peak use, not the daily average:
# Frigate expires recordings hourly, so just before a cleanup the motion tier
# held 64 GiB (67.9 GiB used in all). Recordings kept past it for review items
# took 27 MiB per review-minute, 7 GiB a day over the busiest four days
# (Dec 20-23). Snapshots, previews and thumbnails grew 0.35 GiB a day. ext4
# leaves 97.9% of the claim for files. A smaller claim leaves Frigate on its
# emergency cleanup, which stalled once and filled the disk. Only a claim this
# chart renders has its size in Git; the restore claim was created outside it.
frigate_deployment = frigate_resources.find { |d| d["kind"] == "Deployment" }
frigate_media_claim_name = frigate_deployment.dig("spec", "template", "spec", "volumes")
                                             .find { |v| v["name"] == "media" }
                                             &.dig("persistentVolumeClaim", "claimName")
frigate_media_claim = frigate_resources.find do |d|
  d["kind"] == "PersistentVolumeClaim" && d.dig("metadata", "name") == frigate_media_claim_name
end
if frigate_media_claim
  motion_days = %w[motion continuous].map { |tier| Float(record.fetch(tier).fetch("days")) }.max
  clip_days = %w[alerts detections].map { |tier| Float(record.fetch(tier).fetch("retain").fetch("days")) }.max
  snapshot_retain = frigate_config.fetch("snapshots").fetch("retain")
  snapshot_days = ([snapshot_retain.fetch("default")] + snapshot_retain.fetch("objects", {}).values)
                  .map { |days| Float(days) }.max
  peak_used_gib = motion_days * 64 + [clip_days - motion_days, 0].max * 7 + snapshot_days * 0.35
  needed_gib = peak_used_gib / 0.75 / 0.979
  requested = frigate_media_claim.dig("spec", "resources", "requests", "storage").to_s
  check(requested.match?(/\A\d+Gi\z/), "Frigate media claim size must be in Gi, got #{requested.inspect}")
  check(requested.to_i >= needed_gib,
        "Frigate media claim #{frigate_media_claim_name} requests #{requested} but its retention needs " \
        "#{needed_gib.ceil}Gi to stay above the 25% free PVC alert")
end
# Losing one node must not stop recording, so whichever claim Frigate records to
# needs a policy entry that keeps two Longhorn copies on separate nodes.
reliability_policy = JSON.parse(File.read("docs/operations/reliability-policy.json"))
media_policy = (reliability_policy.fetch("volumes") + reliability_policy.fetch("replica_only_volumes", []))
               .find { |item| item["namespace"] == "frigate" && item["pvc"] == frigate_media_claim_name }
check(media_policy && media_policy.fetch("min_replicas") >= 2,
      "Frigate media claim #{frigate_media_claim_name.inspect} needs a reliability-policy entry with min_replicas >= 2")
values = YAML.load_file("system/istio-system/values.yaml")
bootstrap_namespaces = YAML.load_file("freshlab-secrets/kustomization.yaml").fetch("resources")
  .flat_map { |file| YAML.load_stream(File.read(File.join("freshlab-secrets", file))).compact }
  .select { |d| d["kind"] == "Namespace" }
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
# Source of this check: the home-only rule needs the real client address, so the
# gateway Service is Local; Cilium L2 then drops traffic at a lease holder that
# has no local gateway pod, so the lease must be limited to the pinned nodes.
gateway_service = YAML.safe_load(gateway_infrastructure.dig("data", "service"))
check(gateway_service.dig("spec", "externalTrafficPolicy") == "Local",
      "Shared Gateway Service must use externalTrafficPolicy Local to keep client addresses")
pinned_nodes = gateway_deployment.dig("spec", "template", "spec", "affinity", "nodeAffinity",
                                      "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
                                 &.flat_map { |term| term["matchExpressions"] }
                                 &.find { |expr| expr["key"] == "kubernetes.io/hostname" && expr["operator"] == "In" }
                                 &.fetch("values")
l2_defaults = YAML.load_file("metal/roles/cilium/defaults/main.yml")
l2_gateway_policy = l2_defaults.fetch("cilium_l2_dedicated_policies").find do |policy|
  policy.dig("serviceLabel", "key") == "gateway.networking.k8s.io/gateway-name" &&
    policy.dig("serviceLabel", "value") == "freshlab"
end
check(pinned_nodes && l2_gateway_policy && l2_gateway_policy.fetch("nodes").sort == pinned_nodes.sort,
      "Shared Gateway pods must be pinned to exactly the nodes its L2 announcement policy allows")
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

# LAN DNS answers every *.kleinsorge.dev name with the shared gateway's address,
# so a host served only by a dedicated Argo gateway returns 404 on the LAN.
dedicated_gateways = argocd_resources.select { |d| d["kind"] == "Gateway" }.map { |d| d.dig("metadata", "name") }
argocd_routes = argocd_resources.select { |d| d["kind"] == "HTTPRoute" }
dedicated_https_routes = argocd_routes.select do |route|
  route.dig("spec", "parentRefs").any? { |parent| dedicated_gateways.include?(parent["name"]) && parent["sectionName"] != "http" }
end
check(!dedicated_https_routes.empty?, "Expected Argo hosts on dedicated gateways")
dedicated_https_routes.each do |route|
  hostnames = route.dig("spec", "hostnames")
  lan_route = argocd_routes.find do |candidate|
    candidate.dig("spec", "parentRefs").any? { |parent|
      parent["name"] == gateway.dig("metadata", "name") && parent["namespace"] == "istio-system" && parent["sectionName"] == "https"
    } && candidate.dig("spec", "hostnames") == hostnames
  end
  check(lan_route&.dig("spec", "rules") == route.dig("spec", "rules"),
        "#{hostnames.join(', ')} must also be served by the shared gateway with the same rules")
  check(lan_route.dig("metadata", "annotations", "external-dns.alpha.kubernetes.io/exclude") == "true",
        "#{hostnames.join(', ')} shared-gateway route must not change its public DNS record")
end

# The home-only host must stay out of public DNS and admit only the home LAN on
# the shared gateway. Comparing against the values file keeps the CIDR in one place.
long_table_route = YAML.load_file("apps/long-table/route.yaml")
check(long_table_route.dig("metadata", "annotations", "external-dns.alpha.kubernetes.io/exclude") == "true",
      "The Long Table route must keep its public DNS exclusion")
long_table_policy = routes.find { |d| d["kind"] == "AuthorizationPolicy" && d.dig("metadata", "name") == "long-table-home-only" }
check(long_table_policy&.dig("spec", "action") == "DENY" &&
      long_table_policy.dig("spec", "selector", "matchLabels") == {"gateway.networking.k8s.io/gateway-name" => "freshlab"} &&
      long_table_policy.dig("spec", "rules") == [{"from" => [{"source" => {"notIpBlocks" => [values["longTableHomeCIDR"]]}}],
                                                  "to" => [{"operation" => {"hosts" => ["table.kleinsorge.dev"]}}]}],
      "The Long Table policy must deny table.kleinsorge.dev from outside longTableHomeCIDR on the freshlab gateway")

root_applicationset = argocd_resources.find { |d| d["kind"] == "ApplicationSet" && d.dig("metadata", "name") == "root" }
check(root_applicationset&.dig("spec", "syncPolicy", "applicationsSync") == "sync",
      "ApplicationSet must synchronize the full application lifecycle")
check(root_applicationset&.dig("spec", "syncPolicy", "preserveResourcesOnDeletion") == true,
      "Retired application resources must remain recoverable until explicitly removed")
namespace_option = root_applicationset.dig("spec", "template", "spec", "syncPolicy", "syncOptions").first
check(namespace_option.include?('eq .path.basename "remind"') && namespace_option.include?("CreateNamespace=false"),
      "Remind must use its SOPS-owned namespace without requesting forbidden Namespace creation")

# A Namespace two apps declare raises Argo CD's SharedResourceWarning. Moving a
# live one from the Istio chart to freshlab-secrets still needs one change where
# both declare it: Argo CD prunes by tracking id, so Istio keeps its declaration
# until freshlab-secrets' id is on the live Namespace. List such a Namespace in
# namespaces_in_handoff for that change only.
namespaces_in_handoff = []
doubly_declared = routes.select { |d| d["kind"] == "Namespace" }.map { |d| d.dig("metadata", "name") } &
                  bootstrap_namespaces.map { |d| d.dig("metadata", "name") }
check((doubly_declared - namespaces_in_handoff).empty?,
      "Istio and freshlab-secrets both declare Namespaces: #{(doubly_declared - namespaces_in_handoff).sort.join(', ')}; " \
      "list them under externallyManagedNamespaces once their tracking id names freshlab-secrets")
stale_handoffs = namespaces_in_handoff - doubly_declared
check(stale_handoffs.empty?, "Finished handoffs left in namespaces_in_handoff: #{stale_handoffs.sort.join(', ')}")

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
  # The smoke test requests every routed host, and a stopped app answers 503.
  if route["paused"] || route["retired"]
    check(!routes.any? { |d| d["kind"] == "HTTPRoute" && d["metadata"]["namespace"] == route["namespace"] },
          "Paused or retired app #{route['namespace']} must not render a route")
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
# Argo CD prunes a Namespace by its tracking id. freshlab-secrets must compare
# that id so it takes over the Namespaces it declares; another app can then
# drop a duplicate declaration without deleting the Namespace.
namespace_ignore = root_applicationset.dig("spec", "template", "spec", "ignoreDifferences").find { |r| r["kind"] == "Namespace" }
namespace_filters = namespace_ignore&.dig("jqPathExpressions", 0).to_s
  .match(/\A\{\{ if eq \.path\.basename "freshlab-secrets" \}\}(.+)\{\{ else \}\}(.+)\{\{ end \}\}\z/)
check(namespace_filters, "The Namespace ignore rule must give freshlab-secrets its own annotation filter")
istio_tracked_namespace = {
  "apiVersion" => "v1", "kind" => "Namespace",
  "metadata" => {"name" => "authelia", "annotations" => {
    "argocd.argoproj.io/tracking-id" => "istio-system:/Namespace:istio-system/authelia",
    "kubectl.kubernetes.io/last-applied-configuration" => '{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"authelia"}}'
  }}
}
compared_annotations = lambda do |path|
  output, status = Open3.capture2("jq", "-c", "del(#{path}) | .metadata.annotations", stdin_data: JSON.generate(istio_tracked_namespace))
  check(status.success?, "jq cannot apply the Namespace ignore path #{path}")
  JSON.parse(output)
end
check(compared_annotations.call(namespace_filters[1]) == {"argocd.argoproj.io/tracking-id" => "istio-system:/Namespace:istio-system/authelia"},
      "freshlab-secrets must compare the Namespace tracking id and ignore other annotations")
check(compared_annotations.call(namespace_filters[2]).nil?,
      "Other apps must ignore every Namespace annotation, including the tracking id")
executor =argo.find { |d| d["kind"] == "Role" && d["metadata"]["name"] == "freshlab-workflow-executor" }
check(executor && executor["rules"] == [{"apiGroups"=>["argoproj.io"], "resources"=>["workflowtaskresults"], "verbs"=>["create", "patch"]}],
      "Workflow executor must have only namespace-scoped result permissions")
config = argo.find { |d| d["kind"] == "ConfigMap" && d["metadata"]["name"].end_with?("workflow-controller-configmap") }
check(YAML.safe_load(config["data"]["config"]).dig("workflowDefaults", "spec", "serviceAccountName") == "freshlab-workflow-executor",
      "Workflows without an explicit account need the executor default")

%w[apps/hajimari apps/kube-ops-view apps/librespeed platform/dex platform/grafana apps/frigate].each do |path|
  check(render(path).none? { |d| d["kind"] == "Ingress" }, "#{path} reintroduces obsolete Ingress")
end
%w[apps/excalidraw platform/authelia].each do |path|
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

# Reloader runs with autoReloadAll. Without these opt-outs a create, change or
# delete of a mounted ConfigMap starts Jobs from the maintenance CronJobs and
# recreates their finished Jobs; on 2026-12-21 that ran an unscheduled trim.
# The ConfigMap's ignore also covers Jobs created before the opt-outs existed.
longhorn = render("system/longhorn")
maintenance_cronjobs = longhorn.select { |d| d["kind"] == "CronJob" }
check(maintenance_cronjobs.any?, "Longhorn maintenance CronJobs are missing")
maintenance_cronjobs.each do |cronjob|
  name = cronjob.dig("metadata", "name")
  check(cronjob.dig("metadata", "annotations", "reloader.stakater.com/auto") == "false" &&
        cronjob.dig("spec", "jobTemplate", "metadata", "annotations", "reloader.stakater.com/auto") == "false",
        "#{name} and the Jobs it creates must opt out of Reloader so only the schedule starts them")
  pod = cronjob.dig("spec", "jobTemplate", "spec", "template", "spec")
  mounted = pod.fetch("volumes", []).filter_map { |v| v.dig("configMap", "name") } +
            pod.fetch("containers").flat_map { |c| c.fetch("envFrom", []) }.filter_map { |e| e.dig("configMapRef", "name") }
  mounted.each do |config_name|
    config = longhorn.find { |d| d["kind"] == "ConfigMap" && d.dig("metadata", "name") == config_name }
    check(config&.dig("metadata", "annotations", "reloader.stakater.com/ignore") == "true",
          "ConfigMap #{config_name} used by #{name} must be ignored by Reloader")
  end
end

puts "Health configuration regression checks passed."

# Remind is served without a sign-in proxy, so its probes, Service and
# NetworkPolicy must all reach the port the app itself listens on.
remind = YAML.load_file("apps/remind/deployment.yaml")
remind_pod = remind.dig("spec", "template", "spec")
remind_app = remind_pod["containers"].find { |c| c["name"] == "remind" }
remind_listen = remind_app.fetch("args").filter_map { |a| a[/\A--serve=[^:]*:(\d+)\z/, 1] }.map(&:to_i).first
remind_ports = remind_pod["containers"].flat_map { |c| c.fetch("ports", []) }
resolve_remind_port = lambda do |port|
  port.is_a?(Integer) ? port : remind_app.fetch("ports", []).find { |p| p["name"] == port }&.fetch("containerPort")
end
check(remind_listen, "Remind must name its listen port in --serve")
check(remind_ports.map { |p| p["containerPort"] } == [remind_listen],
      "Remind's pod must expose only the port the app listens on")
%w[readinessProbe livenessProbe startupProbe].each do |probe|
  check(resolve_remind_port.call(remind_app.dig(probe, "httpGet", "port")) == remind_listen,
        "Remind #{probe} must reach the port the app listens on")
end
remind_service = YAML.load_file("apps/remind/service.yaml")
check(remind_service.dig("spec", "ports").map { |p| resolve_remind_port.call(p["targetPort"]) } == [remind_listen],
      "Remind's Service must target the port the app listens on")
remind_ingress = YAML.load_file("apps/remind/networkpolicy.yaml")
check(remind_ingress.dig("spec", "ingress").flat_map { |r| r.fetch("ports", []).map { |p| p["port"] } } == [remind_listen],
      "Remind's NetworkPolicy must admit the gateway to the port the app listens on")

manual_backup_ignore = root_applicationset.dig("spec", "template", "spec", "ignoreDifferences").find do |rule|
  rule["group"] == "volsync.backube" && rule["kind"] == "ReplicationSource"
end
check(manual_backup_ignore && manual_backup_ignore["jsonPointers"] == ["/spec/trigger/manual"],
      "Preserve only operational backup triggers; schedules and pause state must remain reconciled")

# The rollout demo runs as two Kargo Stages (dev and prod) built from one
# Kustomize base. Check each rendered stage, then the pipeline that links them.
policy_values = YAML.load_file("system/policy/values.yaml")
demo_stages = {"rollout-demo-dev" => "rollout-demo-dev.kleinsorge.dev", "rollout-demo" => "rollout-demo.kleinsorge.dev"}
demo_stages.each do |namespace, hostname|
  output, status = Open3.capture2("kubectl", "kustomize", "apps/#{namespace}")
  check(status.success?, "Rollout demo stage #{namespace} must render")
  stage = YAML.load_stream(output).compact
  find = ->(kind, name) { stage.find { |r| r["kind"] == kind && r.dig("metadata", "name") == name } }
  rollout = find.call("Rollout", "rollout-demo")
  route = find.call("HTTPRoute", "rollout-demo")
  canary = rollout&.dig("spec", "strategy", "canary")
  check(canary&.dig("trafficRouting", "plugins", "argoproj-labs/gatewayAPI") == {"httpRoute" => "rollout-demo", "namespace" => namespace},
        "#{namespace} must delegate its own HTTPRoute weighting to the Gateway API traffic router")
  check(route&.dig("spec", "parentRefs", 0, "name") == "freshlab" &&
        route.dig("spec", "parentRefs", 0, "namespace") == "istio-system" &&
        route.dig("spec", "hostnames") == [hostname],
        "#{namespace} must use Freshlab's Istio Gateway and #{hostname}")
  check(route.dig("metadata", "annotations", "external-dns.kubernetes.io/hostname") == hostname,
        "#{namespace} hostname must be discoverable by ExternalDNS")
  weights = route.dig("spec", "rules", 0, "backendRefs").to_h { |ref| [ref["name"], ref["weight"]] }
  check(weights == {"rollout-demo-stable" => 100, "rollout-demo-canary" => 0},
        "#{namespace} route must start with all traffic on stable")
  steps = canary.fetch("steps")
  check(steps.filter_map { |step| step["setWeight"] } == [10, 25, 50, 75, 100],
        "#{namespace} must expose visible weighted canary stages")
  # Kargo waits for the Application to become Healthy, so an indefinite pause
  # would stall every promotion.
  check(steps.select { |step| step.key?("pause") }.all? { |step| step.dig("pause", "duration") },
        "#{namespace} canary pauses must be timed so Kargo promotions can complete")
  analysis = canary.fetch("analysis", {})
  template_name = analysis.dig("templates", 0, "templateName")
  check(find.call("AnalysisTemplate", template_name),
        "#{namespace} background analysis must reference a rendered AnalysisTemplate")
  check(analysis.fetch("args", []).any? { |a| a["name"] == "canary-hash" && a.dig("valueFrom", "podTemplateHashValue") == "Latest" },
        "#{namespace} analysis must measure only the canary ReplicaSet")
  check(find.call("PodMonitor", "rollout-demo")&.dig("spec", "podTargetLabels")&.include?("rollouts-pod-template-hash"),
        "#{namespace} metrics must carry the pod template hash used by canary analysis")
  check(rollout.dig("spec", "progressDeadlineAbort") == true,
        "#{namespace} must abort automatically if a revision stalls")
  stage.select { |r| %w[Rollout Deployment].include?(r["kind"]) }.each do |workload|
    workload.dig("spec", "template", "spec", "containers").each do |container|
      check(container["image"].include?("@sha256:"), "#{namespace} #{container["name"]} image must be pinned by digest")
    end
  end
  loadgen_host = find.call("Deployment", "rollout-demo-loadgen")&.dig("spec", "template", "spec", "containers", 0, "env", 0)
  check(loadgen_host == {"name" => "HOST", "value" => hostname},
        "#{namespace} load generator must exercise its own stage through the Gateway")
  rollout_env = rollout.dig("spec", "template", "spec", "containers", 0, "env", 0)
  check(rollout_env == {"name" => "STAGE", "value" => namespace.delete_prefix("rollout-demo").delete_prefix("-").then { |s| s.empty? ? "prod" : s }},
        "#{namespace} pods must report their stage")
  role = find.call("Role", "rollout-demo-traffic-router")
  check(role&.dig("rules")&.any? { |rule| rule["apiGroups"] == ["gateway.networking.k8s.io"] && rule["resources"] == ["httproutes"] && rule["resourceNames"] == ["rollout-demo"] },
        "#{namespace} traffic router RBAC must be limited to its HTTPRoute")
  check(role&.dig("rules")&.any? { |rule| rule["apiGroups"] == [""] && rule["resources"] == ["services"] && rule["resourceNames"].sort == %w[rollout-demo-canary rollout-demo-stable] },
        "#{namespace} traffic router RBAC must be limited to its Services")
  # Kargo's yaml-update step edits these exact keys.
  image_override = YAML.load_file("apps/#{namespace}/kustomization.yaml").dig("images", 0)
  check(image_override&.key?("newName") && image_override["digest"].to_s.start_with?("sha256:"),
        "#{namespace} kustomization must keep images[0].newName and digest for Kargo promotions")
  route_config = values.fetch("appRoutes").find { |r| r["namespace"] == namespace }
  check(route_config&.dig("customRoute") == true && route_config["hostname"] == hostname,
        "Istio app route configuration must preserve the #{namespace} rollout-managed HTTPRoute")
  check(routes.none? { |r| r["kind"] == "HTTPRoute" && r.dig("metadata", "namespace") == namespace },
        "Istio route chart must leave the #{namespace} HTTPRoute under application ownership")
  check(policy_values.fetch("networkPolicyNamespaces").include?(namespace),
        "#{namespace} must receive the default ingress NetworkPolicies")
  check(root_applicationset.dig("spec", "templatePatch").to_s.include?("kargo.akuity.io/authorized-stage: kargo-rollout-demo:#{namespace == "rollout-demo" ? "prod" : "dev"}"),
        "#{namespace} Application must authorize its Kargo Stage")
end
rollout_app_ignore = root_applicationset.dig("spec", "template", "spec", "ignoreDifferences").find do |rule|
  rule["group"] == "gateway.networking.k8s.io" && rule["kind"] == "HTTPRoute" && rule["name"] == "rollout-demo"
end
check(rollout_app_ignore&.dig("jqPathExpressions") == [".spec.rules[]?.backendRefs[]?.weight"],
      "Only the Rollout demo route weights should be ignored by Argo CD")

kargo = YAML.load_stream(File.read("apps/rollout-demo/kargo.yaml")).compact
kargo_find = ->(kind, name) { kargo.find { |r| r["kind"] == kind && r.dig("metadata", "name") == name } }
check(kargo_find.call("ProjectConfig", "kargo-rollout-demo")&.dig("spec", "promotionPolicies") ==
        [{"stageSelector" => {"name" => "dev"}, "autoPromotionEnabled" => true}],
      "Only the dev Stage may auto-promote rollout demo Freight")
check(kargo_find.call("Stage", "prod")&.dig("spec", "requestedFreight", 0, "sources", "stages") == ["dev"],
      "Prod must only accept rollout demo Freight verified in dev")
%w[dev prod].each do |name|
  check(kargo_find.call("Stage", name)&.dig("spec", "verification", "analysisTemplates", 0, "name") == "rollout-demo-stage-health",
        "Rollout demo #{name} Stage must verify promoted Freight")
end
promote_keys = kargo_find.call("PromotionTask", "promote")&.dig("spec", "steps")&.find { |s| s["uses"] == "yaml-update" }&.dig("config", "updates")&.map { |u| u["key"] }
check(promote_keys == %w[images.0.newName images.0.digest],
      "Rollout demo promotions must update the stage kustomization image override")
check(bootstrap_namespaces.any? { |n| n["kind"] == "Namespace" && n.dig("metadata", "name") == "kargo-rollout-demo" },
      "freshlab-secrets must own the kargo-rollout-demo namespace")
puts "Rollout demo canary and Kargo pipeline checks passed."


# The demo shop is two services, each its own Argo CD application pair (dev and
# prod), namespaces, Kustomize base and Kargo project, so one service's aborted
# canary cannot keep the other from verifying.
shop_services = {
  "shop-web" => {port: 8080, dev_host: "shop-dev.kleinsorge.dev", prod_host: "shop.kleinsorge.dev", extra: "Deployment"},
  "shop-api" => {port: 8081, dev_host: "shop-api-dev.kleinsorge.dev", prod_host: "shop-api.kleinsorge.dev", extra: "StatefulSet"}
}
shop_renders = {}
shop_kargo = []
shop_release_states = {}
alloy_policy = render("system/alloy").find { |r| r["kind"] == "NetworkPolicy" && r.dig("metadata", "name") == "alloy-ingress" }
alloy_senders = alloy_policy.dig("spec", "ingress", 0, "from").map { |f| f.dig("namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") }
ignore_rules = root_applicationset.dig("spec", "template", "spec", "ignoreDifferences")
shop_services.each do |app, svc|
  kargo_resources = YAML.load_stream(File.read("apps/#{app}/kargo.yaml")).compact
  shop_kargo.concat(kargo_resources)
  {"dev" => ["#{app}-dev", svc[:dev_host]], "prod" => [app, svc[:prod_host]]}.each do |stage_name, (namespace, hostname)|
    label = "#{namespace} (#{stage_name})"
    output, status = Open3.capture2("kubectl", "kustomize", "apps/#{namespace}")
    check(status.success?, "#{label} must render")
    env = YAML.load_stream(output).compact
    shop_renders[namespace] = env
    # Argo CD places namespace-less objects in the Application's namespace; the
    # prod render also holds the Kargo project's objects of the same names.
    find = ->(kind, name) { env.find { |r| r["kind"] == kind && r.dig("metadata", "name") == name && [nil, namespace].include?(r.dig("metadata", "namespace")) } }
    rollout = find.call("Rollout", app)
    route = find.call("HTTPRoute", app)
    canary = rollout&.dig("spec", "strategy", "canary")
    check(canary&.dig("trafficRouting", "plugins", "argoproj-labs/gatewayAPI") == {"httpRoute" => app, "namespace" => namespace},
          "#{label} must delegate its own HTTPRoute weighting to the Gateway API traffic router")
    check(canary["stableService"] == "#{app}-stable" && canary["canaryService"] == "#{app}-canary" &&
          find.call("Service", "#{app}-stable") && find.call("Service", "#{app}-canary"),
          "#{label} needs stable and canary Services")
    check(route&.dig("spec", "parentRefs", 0, "name") == "freshlab" && route.dig("spec", "parentRefs", 0, "namespace") == "istio-system" &&
          route.dig("spec", "hostnames") == [hostname] && route.dig("metadata", "annotations", "external-dns.kubernetes.io/hostname") == hostname,
          "#{label} must use Freshlab's Istio Gateway and #{hostname}, discoverable by ExternalDNS")
    check(route.dig("spec", "rules", 0, "backendRefs").to_h { |ref| [ref["name"], ref["weight"]] } == {"#{app}-stable" => 100, "#{app}-canary" => 0},
          "#{label} route must start with all traffic on stable")
    steps = canary.fetch("steps")
    check(steps.filter_map { |step| step["setWeight"] } == [10, 25, 50, 75, 100] &&
          steps.filter_map { |step| step.dig("pause", "duration") } == %w[60s 60s 60s 60s] && steps.count { |step| step.key?("pause") } == 4,
          "#{label} must use the rollout demo's canary steps with timed 60 second pauses")
    analysis = canary.fetch("analysis", {})
    check(analysis["startingStep"] == 1 &&
          analysis.fetch("args", []).any? { |a| a["name"] == "canary-hash" && a.dig("valueFrom", "podTemplateHashValue") == "Latest" },
          "#{label} analysis must start at the first pause and measure only the canary ReplicaSet")
    template = find.call("AnalysisTemplate", analysis.dig("templates", 0, "templateName"))
    check(template, "#{label} background analysis must reference a rendered AnalysisTemplate")
    metrics = template.dig("spec", "metrics").to_h { |m| [m["name"], m] }
    check(metrics.keys.sort == %w[p95-latency success-rate] && metrics.values.all? { |m| m["failureLimit"] == 0 },
          "#{label} analysis must fail on the first bad success-rate or p95 measurement")
    queries = metrics.transform_values { |m| m.dig("provider", "prometheus", "query") }
    check(queries.values.all? { |q| q.include?(%(rollouts_pod_template_hash="{{args.canary-hash}}")) && q.include?(%(namespace="{{args.namespace}}")) },
          "#{label} analysis must select the canary by rollouts_pod_template_hash within its own namespace")
    check(metrics["success-rate"]["successCondition"] == "result[0] >= 0.95" && metrics["p95-latency"]["successCondition"] == "result[0] < 0.5",
          "#{label} analysis must require 95% success and a p95 under 500 ms")
    # A missing numerator series (every response a 5xx) must read as 0%, not as no data.
    check(queries["success-rate"].match?(/\A\(sum\(rate\(shop_http_requests_total\{[^\n]*status!~"5\.\."\}\[1m\]\)\) or on\(\) vector\(0\)\)\s*\/\s*sum\(/),
          "#{label} success rate must report zero when every observed response is a 5xx")
    check(rollout.dig("spec", "progressDeadlineAbort") == true, "#{label} must abort automatically if a revision stalls")
    container = rollout.dig("spec", "template", "spec", "containers", 0)
    check(container["image"].match?(%r{\Aghcr\.io/joekleinsorge/#{app}@sha256:\h{64}\z}) && rollout.dig("spec", "template", "spec", "imagePullSecrets").nil?,
          "#{label} must run the public #{app} image pinned by digest, with no pull secret")
    check(container["readinessProbe"] && container["livenessProbe"] && container.dig("resources", "requests") && container.dig("resources", "limits"),
          "#{label} needs probes, requests and limits")
    check(container["env"].include?({"name" => "OTEL_EXPORTER_OTLP_ENDPOINT", "value" => "http://alloy.alloy.svc.cluster.local:4318"}),
          "#{label} must send traces to Alloy's OTLP/HTTP Service")
    monitor = find.call("PodMonitor", app)
    check(monitor&.dig("spec", "podTargetLabels")&.include?("rollouts-pod-template-hash") &&
          monitor.dig("spec", "selector", "matchLabels") == {"app" => app} && monitor.dig("spec", "podMetricsEndpoints", 0, "interval") == "5s",
          "#{label} metrics must carry the pod template hash and be scraped every 5 seconds")
    if app == "shop-web"
      check(container["env"].first(2) == [{"name" => "API_URL", "value" => "https://#{svc_api_host = shop_services["shop-api"][stage_name == "dev" ? :dev_host : :prod_host]}"},
                                          {"name" => "API_DIAL_ADDR", "value" => "freshlab-istio.istio-system.svc.cluster.local:443"}],
            "#{label} storefront must call the API under #{svc_api_host} through the gateway's in-cluster Service")
      loadgen = find.call("Deployment", "shop-loadgen")&.dig("spec", "template", "spec", "containers", 0)
      check(loadgen&.dig("env", 0) == {"name" => "HOST", "value" => hostname} && loadgen["image"].match?(/@sha256:\h{64}\z/) &&
            loadgen.dig("command", 2).include?("X-Shop-Synthetic"),
            "#{label} load generator must shop at its own storefront through the Gateway and mark its requests synthetic")
    else
      check(container["env"].include?({"name" => "DATABASE_URL", "value" => "postgres://shop@shop-postgres:5432/shop?sslmode=disable"}) &&
            container["env"].include?({"name" => "SYNTHETIC_RETAIN", "value" => "2000"}),
            "#{label} API must use its own namespace's Postgres and cap synthetic data")
      postgres = find.call("StatefulSet", "shop-postgres")
      check(postgres&.dig("spec", "replicas") == 1 && postgres.dig("spec", "template", "spec", "containers", 0, "image").match?(/\Apostgres:[\d.]+-alpine@sha256:\h{64}\z/) &&
            postgres.dig("spec", "template", "spec", "volumes").any? { |v| v["name"] == "data" && v.key?("emptyDir") } && postgres.dig("spec", "volumeClaimTemplates").nil?,
            "#{label} needs one pinned Postgres on emptyDir (demo data, no PVC and no backup)")
    end
    policies = env.select { |r| r["kind"] == "NetworkPolicy" }
    check(policies.any? { |pol| pol["spec"]["podSelector"] == {} && pol["spec"]["policyTypes"] == ["Ingress"] && !pol["spec"].key?("ingress") },
          "#{label} must deny ingress by default")
    http_policy = policies.find { |pol| pol.dig("spec", "podSelector", "matchLabels") == {"app" => app} }
    check(http_policy&.dig("spec", "ingress", 0, "ports") == [{"protocol" => "TCP", "port" => svc[:port]}],
          "#{label} must admit only its own port")
    if app == "shop-api"
      pg_policy = policies.find { |pol| pol.dig("spec", "podSelector", "matchLabels") == {"app" => "shop-postgres"} }
      check(pg_policy&.dig("spec", "ingress")&.flat_map { |i| i["from"] } == [{"podSelector" => {"matchLabels" => {"app" => "shop-api"}}}],
            "#{label} Postgres must admit only shop-api")
    end
    router = find.call("Role", "#{app}-traffic-router")
    check(router&.dig("rules") == [{"apiGroups" => [""], "resources" => ["services"], "resourceNames" => ["#{app}-stable", "#{app}-canary"], "verbs" => ["get"]},
                                   {"apiGroups" => ["gateway.networking.k8s.io"], "resources" => ["httproutes"], "resourceNames" => [app], "verbs" => %w[get update patch]}],
          "#{label} traffic router RBAC must be limited to its two Services and its HTTPRoute")
    # Kargo's yaml-update step edits this exact key.
    images = YAML.load_file("apps/#{namespace}/kustomization.yaml").fetch("images")
    check(images.size == 1 && images[0]["name"] == "ghcr.io/joekleinsorge/#{app}" && images[0]["digest"].to_s.match?(/\Asha256:\h{64}\z/),
          "#{label} kustomization must pin #{app} as its only images[0], by digest")
    route_config = values.fetch("appRoutes").find { |r| r["namespace"] == namespace }
    check(route_config&.dig("customRoute") == true && route_config["hostname"] == hostname,
          "Istio app route configuration must create the #{namespace} namespace and leave its HTTPRoute to the app")
    check(routes.none? { |r| r["kind"] == "HTTPRoute" && r.dig("metadata", "namespace") == namespace },
          "Istio route chart must leave the #{namespace} HTTPRoute under application ownership")
    check(alloy_senders.include?(namespace), "Alloy must admit OTLP from #{namespace}")
    check(root_applicationset.dig("spec", "templatePatch").to_s.match?(/eq \.path\.basename "#{namespace}" \}\}\s*\n\s*metadata:\s*\n\s*annotations:\s*\n\s*kargo\.akuity\.io\/authorized-stage: kargo-#{app}:#{stage_name}\n/),
          "#{label} Application must authorize exactly its own Kargo Stage")
  end
  # The one HTTPRoute whose weights Argo CD ignores for this service.
  route_ignores = ignore_rules.select { |r| r["kind"] == "HTTPRoute" && r["name"] == app }
  check(route_ignores == [{"group" => "gateway.networking.k8s.io", "kind" => "HTTPRoute", "name" => app,
                          "jqPathExpressions" => [".spec.rules[]?.backendRefs[]?.weight"]}],
        "Argo CD must ignore only #{app}'s HTTPRoute backend weights")

  project = "kargo-#{app}"
  of = ->(kind, name = nil) { kargo_resources.select { |r| r["kind"] == kind && (name.nil? || r.dig("metadata", "name") == name) } }
  check(of.call("Project", project).size == 1 && of.call("Project").size == 1, "#{app} needs exactly its own Kargo project")
  policies = of.call("ProjectConfig", project).dig(0, "spec", "promotionPolicies")
  auto_enabled = policies&.dig(0, "autoPromotionEnabled")
  check([true, false].include?(auto_enabled) && policies == [{"stageSelector" => {"name" => "dev"}, "autoPromotionEnabled" => auto_enabled}],
        "Only #{app}'s dev Stage may promote on its own; prod waits for the portal's Deploy")
  warehouse = of.call("Warehouse", app).first
  sub = warehouse&.dig("spec", "subscriptions")
  check(sub&.size == 1 && sub[0].dig("image", "repoURL") == "ghcr.io/joekleinsorge/#{app}" && sub[0].dig("image", "imageSelectionStrategy") == "SemVer",
        "#{app} needs a SemVer Warehouse on only its own public image")
  shop_release_states[app] = [sub[0].dig("image", "constraint"), auto_enabled]
  stages = of.call("Stage").to_h { |st| [st.dig("metadata", "name"), st] }
  check(stages.keys.sort == %w[dev prod] && stages.values.all? { |st| st.dig("metadata", "namespace") == project },
        "#{app} must have dev and prod Stages, the names the portal looks up")
  check(stages["dev"].dig("spec", "requestedFreight", 0, "sources", "direct") == true &&
        stages["prod"].dig("spec", "requestedFreight") == [{"origin" => {"kind" => "Warehouse", "name" => app}, "sources" => {"stages" => ["dev"], "requiredSoakTime" => "2m"}}],
        "#{app} prod must only accept Freight verified in dev and soaked for two minutes")
  {"dev" => "#{app}-dev", "prod" => app}.each do |stage_name, argo_app|
    stage = stages.fetch(stage_name)
    check(stage.dig("spec", "promotionTemplate", "spec", "steps") == [{"task" => {"name" => "promote"}, "vars" => [{"name" => "app", "value" => argo_app}]}],
          "#{app} #{stage_name} must promote into its own Application #{argo_app}")
    check(stage.dig("spec", "verification") == {"analysisTemplates" => [{"name" => "#{app}-stage-health"}], "args" => [{"name" => "namespace", "value" => argo_app}]},
          "#{app} #{stage_name} must verify its own service in its own namespace")
  end
  task = of.call("PromotionTask", "promote").first
  task_steps = task.dig("spec", "steps")
  check(task_steps.map { |st| st["uses"] } == %w[git-clone yaml-update git-commit git-push argocd-update] && task_steps.count { |st| st["uses"] == "git-push" } == 1,
        "#{app} promotions must clone, update, commit, push and sync in that order")
  check(task_steps[1].dig("config", "updates").map { |u| u["key"] } == ["images.0.digest"] &&
        task_steps[1].dig("config", "path") == "./repo/apps/${{ vars.app }}/kustomization.yaml" &&
        task.dig("spec", "vars").include?({"name" => "imageRepo", "value" => "ghcr.io/joekleinsorge/#{app}"}),
        "#{app} promotions must update only its own image's digest")
  check(task_steps[4].dig("config", "apps") == [{"name" => "${{ vars.app }}"}], "#{app} must sync and wait on only its own Application")
  health = of.call("AnalysisTemplate", "#{app}-stage-health").first
  check(health&.dig("metadata", "namespace") == project &&
        health.dig("spec", "metrics", 0, "provider", "prometheus", "query").match?(/\A\(sum\(rate\(shop_http_requests_total\{[^\n]*app="#{app}"[^\n]*status!~"5\.\."\}\[2m\]\)\) or on\(\) vector\(0\)\)\s*\/\s*sum\(/),
        "#{app} Stage health must read only #{app} and report zero when every observed response is a 5xx")
  check(bootstrap_namespaces.any? { |n| n.dig("metadata", "name") == project && n.dig("metadata", "labels", "kargo.akuity.io/project") == "true" },
        "freshlab-secrets must own the #{project} namespace")
end
# The approved sequential demo admits one exact faulty tag or pauses one dev
# Stage for cleanup. The other service must stay on the verified good release.
bootstrap = ["1.0.1", true]
good = ["1.1.1", true]
fault = ["1.2.1", true]
recovering = ["1.1.1", false]
check([[bootstrap, bootstrap], [good, good], [good, fault], [fault, good], [good, recovering], [recovering, good]].include?(shop_release_states.values),
      "Shop Warehouse admission and dev auto-promotion must match a documented release state, got #{shop_release_states.inspect}")
check(ignore_rules.select { |r| r["group"] == "gateway.networking.k8s.io" && r["kind"] == "HTTPRoute" }.map { |r| r["name"] }.sort == %w[rollout-demo shop-api shop-web],
      "Argo CD must ignore HTTPRoute weights for no route beyond rollout-demo, shop-web and shop-api")
# Portal entries: each service's environments are its own namespaces and Argo CD applications.
portal_config = JSON.parse(File.read("platform/rollout-portal/config.json"))
shop_services.each do |app, svc|
  entry = portal_config.fetch("apps").find { |a| a["name"] == app }
  api_path = app == "shop-api" ? "/api/info" : ""
  check(entry && entry.values_at("project", "repo", "image") == ["kargo-#{app}", "joekleinsorge/demo-shop", "ghcr.io/joekleinsorge/#{app}"] &&
        entry["metrics"].keys.sort == %w[p95-latency success-rate] &&
        entry["environments"] == [
          {"name" => "dev", "namespace" => "#{app}-dev", "rollout" => app, "argocdApp" => "#{app}-dev", "url" => "https://#{svc[:dev_host]}#{api_path}"},
          {"name" => "prod", "namespace" => app, "rollout" => app, "argocdApp" => app, "url" => "https://#{svc[:prod_host]}#{api_path}"}],
        "The rollout portal must list #{app} with its own project, image and one dev and one prod environment")
end
hajimari_urls = YAML.load_file("apps/hajimari/values.yaml", aliases: true).to_s
%w[https://shop.kleinsorge.dev https://shop-dev.kleinsorge.dev https://shop-api.kleinsorge.dev/api/info https://shop-api-dev.kleinsorge.dev/api/info].each do |url|
  check(hajimari_urls.include?(url), "Hajimari must link #{url}")
end
# The portal has no login, so the shared gateway admits only the home network to it.
portal_policy = routes.find { |d| d["kind"] == "AuthorizationPolicy" && d.dig("metadata", "name") == "rollout-portal-home-only" }
check(portal_policy&.dig("spec", "action") == "DENY" &&
      portal_policy.dig("spec", "selector", "matchLabels") == {"gateway.networking.k8s.io/gateway-name" => "freshlab"} &&
      portal_policy.dig("spec", "rules") == [{"from" => [{"source" => {"notIpBlocks" => [values["longTableHomeCIDR"]]}}],
                                              "to" => [{"operation" => {"hosts" => ["deploy.kleinsorge.dev"]}}]}],
      "The rollout portal host must deny every source outside longTableHomeCIDR on the freshlab gateway")
puts "Demo shop rollout, route, Kargo and portal checks passed."

# Without a labelled Git credential, a Kargo project's promotions stop at
# git-push with "could not read Username", and Kargo never retries an errored
# Promotion of the same Freight on its own. One credential in Kargo's shared
# resources namespace serves every project. SOPS leaves metadata in the clear,
# so this needs no decryption key.
generated_secrets = YAML.load_file("freshlab-secrets/secret-generator.yaml").fetch("files").flat_map do |file|
  YAML.load_stream(File.read("freshlab-secrets/#{file}")).compact
end
kargo_pipelines = Dir.glob("apps/*/kargo.yaml").to_h do |path|
  [File.basename(File.dirname(path)), YAML.load_stream(File.read(path)).compact]
end
expected_kargo_apps = %w[disney-alerts excalidraw immich kindle-weather long-table openfi paperless remind rollout-demo romm shop-api shop-web]
check(kargo_pipelines.keys.sort == expected_kargo_apps,
      "Expected Kargo pipelines for #{expected_kargo_apps}, found #{kargo_pipelines.keys.sort}")
pushing_kargo_projects = kargo_pipelines.filter_map do |_app, resources|
  pushes = resources.any? do |r|
    (r.dig("spec", "steps") || r.dig("spec", "promotionTemplate", "spec", "steps") || []).any? { |s| s["uses"] == "git-push" }
  end
  resources.find { |r| r["kind"] == "Project" }&.dig("metadata", "name") if pushes
end
check(pushing_kargo_projects.sort == expected_kargo_apps.map { |a| "kargo-#{a}" }.sort,
      "Every Kargo pipeline must push its promotions, found projects #{pushing_kargo_projects.sort}")
# Every Application tracks main. A desiredRevision ties Stage health to the
# promotion's own commit, so the next commit on main marks the Stage Unhealthy
# and Kargo skips its verification.
kargo_pipelines.each do |app, resources|
  steps = resources.flat_map { |r| r.dig("spec", "steps") || r.dig("spec", "promotionTemplate", "spec", "steps") || [] }
  steps.select { |s| s["uses"] == "argocd-update" }.each do |s|
    check(s.dig("config", "apps").to_a.none? { |a| a["sources"].to_a.any? { |src| src.key?("desiredRevision") } },
          "#{app} argocd-update must not pin desiredRevision while its Application tracks main")
  end
  # Kargo renames a PromotionTask's steps when it inflates them, so a step
  # reaches a sibling's output only through task.outputs.
  resources.select { |r| r["kind"] == "PromotionTask" }.each do |task|
    check(!task["spec"].to_yaml.match?(/\$\{\{\s*outputs\./),
          "#{app} PromotionTask steps must read sibling outputs through task.outputs")
  end
end
shared_git = generated_secrets.select do |s|
  s["kind"] == "Secret" && s.dig("metadata", "namespace") == "kargo-shared-resources" &&
    s.dig("metadata", "labels", "kargo.akuity.io/cred-type") == "git"
end
check(shared_git.size == 1,
      "freshlab-secrets must create one Git credential Secret in kargo-shared-resources, or Kargo cannot push any promotion")
check(generated_secrets.none? { |s| s["kind"] == "Secret" && s.dig("metadata", "labels", "kargo.akuity.io/cred-type") == "git" && s.dig("metadata", "namespace") != "kargo-shared-resources" },
      "Kargo Git credentials belong in kargo-shared-resources, not copied into each project")
shared_registry = generated_secrets.select do |s|
  s["kind"] == "Secret" && s.dig("metadata", "namespace") == "kargo-shared-resources" &&
    s.dig("metadata", "labels", "kargo.akuity.io/cred-type") == "image"
end
check(shared_registry.size == 1,
      "freshlab-secrets must create one registry credential in kargo-shared-resources, or Kargo cannot read the private Disney alerts and Long Table images")
kargo_namespaces = bootstrap_namespaces.select { |n| n.dig("metadata", "labels", "kargo.akuity.io/project") == "true" }.map { |n| n.dig("metadata", "name") }
check((pushing_kargo_projects - kargo_namespaces).empty?,
      "freshlab-secrets must declare a labelled Namespace for each Kargo project, missing #{(pushing_kargo_projects - kargo_namespaces).sort}")
# Only the stated apps may promote themselves; The Long Table and Kindle Weather
# stay manual (Claude allowance; a `latest` tag that may point at a rolled-back
# build) and OpenFI stays manual while its image workflow also publishes from a
# branch other than main.
# The shop release-state check owns its temporary dev auto-promotion hold.
auto_apps = kargo_pipelines.reject { |app, _| shop_services.key?(app) }.select do |_app, resources|
  resources.any? { |r| r["kind"] == "ProjectConfig" && r.dig("spec", "promotionPolicies").to_a.any? { |p| p["autoPromotionEnabled"] } }
end.keys.sort
check(auto_apps == %w[disney-alerts remind rollout-demo],
      "Non-shop Kargo auto-promotion must match the existing allowlist, found #{auto_apps}")
# The Argo CD Application must name the Stage that may update it.
applicationset_patch = root_applicationset.dig("spec", "templatePatch").to_s
(expected_kargo_apps - %w[rollout-demo shop-api shop-web]).each do |app|
  check(applicationset_patch.include?(%(eq .path.basename "#{app}")) && applicationset_patch.include?("kargo.akuity.io/authorized-stage: kargo-#{app}:production"),
        "#{app} Application must authorize its Kargo Stage")
  next if %w[kindle-weather].include?(app)
  stage = kargo_pipelines.fetch(app).find { |r| r["kind"] == "Stage" }
  check(stage.dig("spec", "verification", "analysisTemplates") == [{"name" => "web-check", "kind" => "ClusterAnalysisTemplate"}] &&
          stage.dig("spec", "verification", "args", 0, "name") == "url",
        "#{app} Stage must run the shared web check with its URL")
end
check(render("system/kargo").any? { |r| r["kind"] == "ClusterAnalysisTemplate" && r.dig("metadata", "name") == "web-check" },
      "system/kargo must render the shared web-check ClusterAnalysisTemplate that every Stage names")
# Argo CD applies only what its source renders, so a pipeline file that no
# kustomization or chart template includes never reaches the cluster.
expected_kargo_apps.each do |app|
  dir = "apps/#{app}"
  rendered =
    if File.exist?("#{dir}/Chart.yaml")
      render(dir)
    elsif File.exist?("#{dir}/kustomization.yaml")
      YAML.load_stream(Open3.capture2("kubectl", "kustomize", dir).first).compact
    else
      Dir.glob("#{dir}/*.{yaml,yml}").flat_map { |f| YAML.load_stream(File.read(f)).compact }
    end
  kinds = rendered.select { |r| r["apiVersion"].to_s.start_with?("kargo.akuity.io/") }.map { |r| r["kind"] }
  check((%w[Project Warehouse Stage] - kinds).empty?,
        "#{app} must render its Kargo Project, Warehouse and Stage, or Argo CD never applies the pipeline")
  next if %w[kindle-weather rollout-demo].include?(app)
  warehouse = kargo_pipelines.fetch(app).find { |r| r["kind"] == "Warehouse" }
  # Without these, Kargo fetches every tag's manifest on each poll and exhausts
  # shared registry pull limits, and SemVer without a constraint admits prereleases.
  image_subs = warehouse.dig("spec", "subscriptions").map { |sub| sub["image"] }
  image_subs.select { |i| %w[SemVer NewestBuild].include?(i["imageSelectionStrategy"]) }.each do |i|
    check(i["cacheByTag"] == true, "#{app} #{i["repoURL"]} must cache tag manifests between polls")
  end
  image_subs.select { |i| i["imageSelectionStrategy"] == "SemVer" }.each do |i|
    check(i["constraint"], "#{app} #{i["repoURL"]} needs a SemVer constraint so prereleases are not offered")
  end
end
# OpenFI's isolated AppProject refuses Kargo kinds and the kargo-openfi
# namespace unless it names them.
openfi_project = argocd_resources.find { |d| d["kind"] == "AppProject" && d.dig("metadata", "name") == "openfi" }
check(openfi_project&.dig("spec", "destinations").to_a.any? { |d| d["namespace"] == "kargo-openfi" } &&
        openfi_project.dig("spec", "clusterResourceWhitelist").to_a.any? { |r| r["group"] == "kargo.akuity.io" && r["kind"] == "Project" },
      "The openfi Argo CD project must allow the kargo-openfi namespace and the Kargo Project kind")
# The Long Table's gateway admits only the home network, so its check calls the
# Service and the app's NetworkPolicy must admit the project namespace.
long_table_stage = kargo_pipelines.fetch("long-table").find { |r| r["kind"] == "Stage" }
check(long_table_stage.dig("spec", "verification", "args", 0, "value").to_s.start_with?("http://long-table.long-table.svc/"),
      "The Long Table check must call the in-cluster Service, which the home-only gateway policy does not apply to")
long_table_policy = YAML.load_stream(File.read("apps/long-table/networkpolicy.yaml")).compact.find { |d| d.dig("metadata", "name") == "long-table-ingress" }
check(long_table_policy.dig("spec", "ingress").flat_map { |i| i["from"] }.any? { |f| f.dig("namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") == "kargo-long-table" },
      "The Long Table must admit its Kargo project namespace for the post-deploy check")
immich_warehouse = kargo_pipelines.fetch("immich").find { |r| r["kind"] == "Warehouse" }
check(immich_warehouse.dig("spec", "freightCreationCriteria", "expression").to_s.include?("immich-machine-learning"),
      "Immich Freight must be created only when server and machine learning versions match")
puts "Kargo Git credential checks passed."

# Kargo's UI fetches Dex discovery and exchanges its PKCE code from the
# browser. Without a CORS origin for it, SSO Login fails with "OIDC: Failed to
# fetch".
kargo_ui_origin = "https://#{YAML.load_file('system/kargo/values.yaml').dig('kargo', 'api', 'host')}"
dex_config_secret = render("platform/dex").find { |d| d["kind"] == "Secret" && d.dig("data", "config.yaml") }
dex_config = YAML.safe_load(dex_config_secret.dig("data", "config.yaml").unpack1("m"))
check(dex_config.dig("web", "allowedOrigins").to_a.include?(kargo_ui_origin),
      "Dex must allow CORS from the Kargo UI at #{kargo_ui_origin} or Kargo SSO cannot reach Dex")

# RomM signs in with the shared Dex login. Dex refuses the sign-in unless a
# static client has RomM's client id and exact callback URL, and RomM gives no
# admin role unless it asks for the groups claim and names the admin group.
romm_env = YAML.load_stream(File.read("apps/romm/deployment.yaml")).compact
               .find { |d| d.dig("metadata", "name") == "romm" }
               .dig("spec", "template", "spec", "containers")
               .find { |c| c["name"] == "romm" }.fetch("env")
               .to_h { |e| [e["name"], e["value"] || e["valueFrom"]] }
romm_client = dex_config.fetch("staticClients").find { |c| c["id"] == romm_env["OIDC_CLIENT_ID"] }
check(romm_env["OIDC_ENABLED"] == "true" && romm_client,
      "RomM OIDC must name a Dex static client, got #{romm_env['OIDC_CLIENT_ID'].inspect}")
check(romm_client.fetch("redirectURIs").include?(romm_env["OIDC_REDIRECT_URI"]) &&
        romm_env["OIDC_REDIRECT_URI"].end_with?("/api/oauth/openid"),
      "Dex client #{romm_client['id']} must allow RomM's callback #{romm_env['OIDC_REDIRECT_URI'].inspect}")
check(romm_env["OIDC_SERVER_APPLICATION_URL"] == dex_config.fetch("issuer"),
      "RomM must discover Dex at its issuer #{dex_config.fetch('issuer')}")
check(romm_env["OIDC_CLAIM_ROLES"] == "groups" &&
        dex_config.fetch("staticPasswords").find { |u| u["username"] == "admin" }
                  .fetch("groups").include?(romm_env["OIDC_ROLE_ADMIN"]),
      "The Dex admin must reach RomM as an admin through the groups claim")

# The rollout portal acts on Rollouts and creates Kargo Promotions with no
# login (by choice, like the Rollouts dashboard), so its rights and network
# exposure must stay narrow.
output, status = Open3.capture2("kubectl", "kustomize", "platform/rollout-portal")
check(status.success?, "Rollout portal must render")
portal = YAML.load_stream(output).compact
portal_find = ->(kind, name) { portal.find { |r| r["kind"] == kind && r.dig("metadata", "name").to_s.start_with?(name) } }
portal_deploy = portal_find.call("Deployment", "rollout-portal")
portal_image = portal_deploy.dig("spec", "template", "spec", "containers", 0, "image")
check(portal_image.include?("@sha256:"), "Rollout portal image must be pinned by digest")
check(!portal_image.end_with?("0" * 64) || portal_deploy.dig("spec", "replicas") == 0,
      "Publish the rollout portal image and pin its digest before scaling it up")
portal_args = portal_deploy.dig("spec", "template", "spec", "containers", 0, "args")
check(portal_args.include?("-auth=none"),
      "Rollout portal runs without login; -auth=proxy would trust headers any visitor can send")
portal_policy = portal_find.call("NetworkPolicy", "rollout-portal-ingress")
portal_sources = portal_policy.dig("spec", "ingress").flat_map { |rule| rule["from"] }
check(portal_sources.filter_map { |s| s.dig("namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") } == ["istio-system"] &&
        portal_sources.all? { |s| s["namespaceSelector"] || s["ipBlock"] },
      "Only the shared Gateway (and node probes) may reach the rollout portal")
check(!portal.any? { |r| %w[ClusterRole ClusterRoleBinding].include?(r["kind"]) },
      "Rollout portal must not carry cluster-wide RBAC")
portal_egress = portal_find.call("CiliumNetworkPolicy", "rollout-portal-egress")
egress_ports = portal_egress["spec"]["egress"].flat_map { |rule| (rule["toPorts"] || []).flat_map { |p| p["ports"].map { |x| x["port"] } } }
check(egress_ports.sort == %w[15020 3100 443 53 9090],
      "Rollout portal may reach only DNS, the gateway's metrics port, Prometheus, Loki and HTTPS")
monitor = portal_find.call("PodMonitor", "istio-gateway-requests")
keep = monitor.dig("spec", "podMetricsEndpoints", 0, "metricRelabelings").find { |r| r["action"] == "keep" }
check(keep && keep["regex"] == "istio_requests_total|istio_request_duration_milliseconds_bucket",
      "The gateway PodMonitor must keep only request counts and latency buckets")
gateway_access = routes.find { |d| d["kind"] == "Role" && d.dig("metadata", "name") == "rollout-portal" && d.dig("metadata", "namespace") == "istio-system" }
check(gateway_access && gateway_access["rules"] == [{"apiGroups" => [""], "resources" => ["pods"], "verbs" => ["list"]}],
      "istio-system must let the rollout portal list pods and nothing else")
portal_route = values.fetch("appRoutes").find { |r| r["namespace"] == "rollout-portal" }
portal_http = routes.find { |d| d["kind"] == "HTTPRoute" && d.dig("metadata", "namespace") == "rollout-portal" }
check(portal_http&.dig("spec", "hostnames") == [portal_route&.dig("hostname")] &&
        portal_http.dig("spec", "rules", 0, "backendRefs", 0, "name") == "rollout-portal",
      "Rollout portal must be served by the Istio route chart at its appRoutes hostname")
platform_project = argo.find { |d| d["kind"] == "AppProject" && d.dig("metadata", "name") == "platform" }
check(platform_project&.dig("spec", "destinations")&.any? { |d| d["namespace"] == "rollout-portal" },
      "The platform AppProject must allow the rollout-portal namespace")

portal_config = JSON.parse(portal_find.call("ConfigMap", "rollout-portal-config").dig("data", "config.json"))
portal_binding = {
  "roleRef" => {"apiGroup" => "rbac.authorization.k8s.io", "kind" => "Role", "name" => "rollout-portal"},
  "subjects" => [{"kind" => "ServiceAccount", "name" => "rollout-portal", "namespace" => "rollout-portal"}]
}
portal_config.fetch("apps").each do |app|
  app.fetch("environments").each do |stage|
    dir = shop_renders.key?(stage["namespace"]) || demo_stages.key?(stage["namespace"]) ? "apps/#{stage['namespace']}" : nil
    check(dir, "Rollout portal environment #{stage['namespace']} has no known manifests to grant access")
    rendered = shop_renders[stage["namespace"]] || YAML.load_stream(Open3.capture2("kubectl", "kustomize", dir).first).compact
    # Argo CD places namespace-less objects in the stage's namespace; the prod
    # render also holds the Kargo project's Role of the same name.
    local = ->(r) { [nil, stage["namespace"]].include?(r.dig("metadata", "namespace")) }
    objects = rendered.select { |r| r.dig("metadata", "name") == "rollout-portal" && local.call(r) }
    rollout = stage.fetch("rollout")
    allowed_rules = [
      {"apiGroups" => ["argoproj.io"], "resources" => ["rollouts"], "resourceNames" => [rollout], "verbs" => %w[get patch]},
      {"apiGroups" => ["argoproj.io"], "resources" => ["rollouts/status"], "resourceNames" => [rollout], "verbs" => ["patch"]},
      {"apiGroups" => ["argoproj.io"], "resources" => ["analysisruns"], "verbs" => %w[get list]},
      {"apiGroups" => ["apps"], "resources" => ["replicasets"], "verbs" => ["list"]},
      {"apiGroups" => [""], "resources" => ["events"], "verbs" => %w[list create]}
    ]
    check(objects.select { |r| r["kind"] == "Role" }.map { |r| r["rules"] } == [allowed_rules],
          "#{stage['namespace']} must grant the rollout portal only its Rollout #{rollout} and supporting reads and Events")
    check(objects.select { |r| r["kind"] == "RoleBinding" }.map { |r| r.slice("roleRef", "subjects") } == [portal_binding],
          "#{stage['namespace']} must bind only its rollout-portal Role to the rollout portal ServiceAccount")
  end
  project = app.fetch("project")
  objects = (kargo + shop_kargo).select { |r| r.dig("metadata", "name") == "rollout-portal" && r.dig("metadata", "namespace") == project }
  allowed_rules = [
    {"apiGroups" => ["kargo.akuity.io"], "resources" => ["stages"], "resourceNames" => app.fetch("environments").map { |s| s.fetch("name") }, "verbs" => %w[get promote]},
    {"apiGroups" => ["kargo.akuity.io"], "resources" => ["freights"], "verbs" => %w[get list]},
    {"apiGroups" => ["kargo.akuity.io"], "resources" => ["promotions"], "verbs" => ["create"]}
  ]
  if (demo = app["errorDemo"])
    # Kargo names a Freight after its contents (GenerateFreightID), so the
    # one build the portal may delete is the demo's broken build.
    freight = Digest::SHA1.hexdigest("Warehouse/#{demo.fetch('warehouse')}:#{app.fetch('image')}:#{demo.fetch('version')}@#{demo.fetch('digest')}")
    allowed_rules = [
      allowed_rules[0],
      {"apiGroups" => ["kargo.akuity.io"], "resources" => ["freights"], "verbs" => %w[get list create]},
      {"apiGroups" => ["kargo.akuity.io"], "resources" => ["freights"], "resourceNames" => [freight], "verbs" => ["delete"]},
      {"apiGroups" => ["kargo.akuity.io"], "resources" => ["promotions"], "verbs" => %w[create list]}
    ]
  end
  check(objects.select { |r| r["kind"] == "Role" }.map { |r| r["rules"] } == [allowed_rules],
        "#{project} must let the rollout portal promote exactly its configured Stages and read Freight, and delete only its error demo's build")
  check(objects.select { |r| r["kind"] == "RoleBinding" }.map { |r| r.slice("roleRef", "subjects") } == [portal_binding],
        "#{project} must bind only its rollout-portal Role to the rollout portal ServiceAccount")
end
puts "Rollout portal exposure and RBAC checks passed."

monitoring = render("system/kube-prometheus-stack")
prom = monitoring.find { |o| o["kind"] == "Prometheus" }
claim = prom.dig("spec", "storage", "volumeClaimTemplate")
check(claim.dig("metadata", "name") == "prometheus-replicated" &&
      claim.dig("spec", "storageClassName") == "longhorn-retain",
      "Changing the Prometheus claim identity requires a history migration plan")
targets = YAML.safe_load_file("system/kube-prometheus-stack/values.yaml", aliases: true)
              .dig("kube-prometheus-stack", "prometheus", "prometheusSpec", "additionalScrapeConfigs")
check(targets.any? { |job| job["job_name"] == "blackbox-http" &&
      job["static_configs"].any? { |g| g["targets"].any? { |url| url == "https://kindle-weather.kleinsorge.dev" } } },
      "Kindle Weather requires the common blackbox probe")
# A home path naming a file nothing writes makes the monitoring Grafana answer
# "Failed to load home dashboard" to every anonymous visitor (found 2026-12-28).
# The sidecar writes each labelled ConfigMap key to FOLDER/<grafana_folder>/<key>.
monitoring_grafana_ini = monitoring.find { |d| d["kind"] == "ConfigMap" && d.dig("metadata", "name") == "kube-prometheus-stack-grafana" }
                                   .dig("data", "grafana.ini")
home_path = monitoring_grafana_ini[/^\[dashboards\]\n(?:[^\[\n].*\n)*?default_home_dashboard_path = (\S+)$/, 1]
dashboard_sidecar = monitoring.find { |d| d["kind"] == "Deployment" && d.dig("metadata", "name") == "kube-prometheus-stack-grafana" }
                              .dig("spec", "template", "spec", "containers").find { |c| c["name"] == "grafana-sc-dashboard" }
sidecar_env = dashboard_sidecar.fetch("env").to_h { |env| [env["name"], env["value"]] }
sidecar_files = render("platform/grafana").select do |d|
  d["kind"] == "ConfigMap" && d.dig("metadata", "labels", sidecar_env.fetch("LABEL")) == sidecar_env.fetch("LABEL_VALUE")
end.flat_map do |configmap|
  folder = configmap.dig("metadata", "annotations", sidecar_env.fetch("FOLDER_ANNOTATION"))
  configmap.fetch("data").keys.map { |key| File.join(*[sidecar_env.fetch("FOLDER"), folder, key].compact) }
end
check(home_path && sidecar_files.include?(home_path),
      "Monitoring Grafana's default_home_dashboard_path #{home_path.inspect} must name a file the dashboard sidecar writes: #{sidecar_files.sort.join(", ")}")
rules = (monitoring + YAML.load_stream(File.read("apps/kindle-weather/prometheusrule.yaml")).compact)
        .select { |o| o["kind"] == "PrometheusRule" }.flat_map { |o| o["spec"]["groups"] }
        .flat_map { |group| group["rules"] }
check(rules.count { |rule| rule["alert"] && rule["expr"].to_s.include?('probe_success{job="blackbox-http"') } == 1,
      "Keep one shared blackbox alert for the same endpoint failure")
# On 2026-12-24 metal1's root crossed FreshlabNodeFilesystemLow with 141 GiB of
# images, most unused, because kubelet only collected images above 75% used.
# The local-disk branch of the rule is the last comparison in its expression.
filesystem_low = rules.find { |rule| rule["alert"] == "FreshlabNodeFilesystemLow" }
free_fraction = filesystem_low && filesystem_low["expr"].to_s[/<\s*(0\.\d+)\)?\s*\z/, 1]
kubelet_args = YAML.load_file("metal/roles/k3s/defaults/main.yml").fetch("k3s_kubelet_args")
image_gc_high = kubelet_args.find { |arg| arg.start_with?("image-gc-high-threshold=") }&.split("=")&.last
check(free_fraction && image_gc_high,
      "FreshlabNodeFilesystemLow needs a local-disk threshold and k3s needs image-gc-high-threshold")
check(Integer(image_gc_high) < (1 - Float(free_fraction)) * 100,
      "kubelet image-gc-high-threshold=#{image_gc_high} must sit below FreshlabNodeFilesystemLow's " \
      "#{((1 - Float(free_fraction)) * 100).round}% used line so unused images go before the alert fires")
# On 2026-12-26 metal2's Longhorn replicas, ext4 reserve and in-use images sat
# above the collection line, so every kubelet pass deleted all unused images and
# the VolSync mover image was pulled again before nearly every backup slot.
# Longhorn can fill a disk past any line below the alert, so only a minimum age
# bounds that, to one pull of each image a day.
image_ttl = kubelet_args.find { |arg| arg.start_with?("minimum-image-ttl-duration=") }&.split("=", 2)&.last.to_s
duration_units = { "h" => 3600, "m" => 60, "s" => 1, "ms" => 0.001 }
image_ttl_seconds = image_ttl.scan(/(\d+(?:\.\d+)?)(h|ms|m|s)/).sum { |n, unit| Float(n) * duration_units.fetch(unit) }
check(image_ttl.match?(/\A(?:\d+(?:\.\d+)?(?:h|ms|m|s))+\z/) && image_ttl_seconds >= 24 * 3600,
      "kubelet minimum-image-ttl-duration=#{image_ttl.inspect} must keep unused images at least 24h, so a node " \
      "whose Longhorn data is over the collection line pulls a backup mover image at most once a day")

longhorn_default_settings = YAML.safe_load(
  render("system/longhorn").find { |d| d["kind"] == "ConfigMap" && d.dig("metadata", "name") == "longhorn-default-setting" }
                           .dig("data", "default-setting.yaml")
)
check(longhorn_default_settings["replica-auto-balance"] == "disabled",
      "Longhorn auto-balance rebuilds every copy on a briefly not-ready node and deletes the duplicate when it returns (NODE-007)")
puts "Longhorn replica placement checks passed."

# Snapshot-mode backups copy each snapshot into a temporary claim. On the
# source's two-replica class Longhorn then rebuilt that whole copy onto a
# second node; on 2026-12-24 such rebuilds onto metal1 saturated the NVMe etcd
# shares and the node went NotReady.
volsync = render("system/volsync-system")
volsync_classes = volsync.select { |d| d["kind"] == "StorageClass" }.to_h { |d| [d.dig("metadata", "name"), d] }
backup_sources = volsync.select { |d| d["kind"] == "ReplicationSource" }
frigate_sources = backup_sources.select { |source| source.dig("metadata", "namespace") == "frigate" }
archived_claims = reliability_policy.fetch("preserved_offline_claims")
                                    .select { |item| item["namespace"] == "frigate" }
                                    .map { |item| item.fetch("pvc") }
recording_claims = [frigate_media_claim_name, *archived_claims]
check(frigate_sources.none? do |source|
        source.dig("metadata", "name") == "frigate-media" || recording_claims.include?(source.dig("spec", "sourcePVC"))
      end, "Frigate recording claims must not have a VolSync source")
frigate_config_source = frigate_sources.find { |source| source.dig("metadata", "name") == "frigate-config" }
check(frigate_config_source&.dig("spec", "paused") == false &&
      frigate_config_source.dig("spec", "sourcePVC") == "frigate-config" &&
      !frigate_config_source.dig("spec", "trigger", "schedule").to_s.empty?,
      "Frigate settings must still have an active scheduled backup")
backup_sources.reject { |s| s.dig("spec", "restic", "copyMethod") == "Direct" }.each do |source|
  copy_class = volsync_classes[source.dig("spec", "restic", "storageClassName")]
  check(copy_class&.dig("parameters", "numberOfReplicas") == "1" && copy_class["reclaimPolicy"] == "Delete",
        "#{source.dig("metadata", "namespace")}/#{source.dig("metadata", "name")} must copy its snapshot " \
        "into the one-replica, Delete-reclaim class volsync-system renders")
end
# Plex and Jellyfin config copies caused most of those stalls, so they read the
# live claim instead. That RWO claim mounts only on the app's node, so the
# mover must require the node of the pods that mount it.
{
  ["plex", "pms-config-plex-0"] => YAML.load_file("apps/plex/ss.yaml"),
  ["jellyfin", "jellyfin-config"] => YAML.load_file("apps/jellyfin/deployment.yaml")
}.each do |(namespace, pvc), workload|
  source = backup_sources.find { |s| s.dig("metadata", "namespace") == namespace && s.dig("metadata", "name") == pvc }
  check(source&.dig("spec", "restic", "copyMethod") == "Direct", "#{namespace}/#{pvc} must back up with copyMethod Direct")
  check(!source.dig("spec", "restic", "moverAffinity", "nodeAffinity"),
        "#{namespace}/#{pvc} must be able to follow the app onto any node")
  pod_labels = workload.dig("spec", "template", "metadata", "labels")
  terms = source.dig("spec", "restic", "moverAffinity", "podAffinity", "requiredDuringSchedulingIgnoredDuringExecution").to_a
  check(terms.any? do |term|
          selector = term.dig("labelSelector", "matchLabels").to_h
          term["topologyKey"] == "kubernetes.io/hostname" && !selector.empty? && selector <= pod_labels
        end, "#{namespace}/#{pvc} mover must require the node of the #{workload.dig("metadata", "name")} pods")
end
# Longhorn placed each single copy on the disk with the most unscheduled
# space, which was metal1's, and the copy writes stalled etcd on every voter
# (2026-12-25).  The class must require a tag that only metal2 and metal3 carry.
clone_selector = volsync_classes.fetch("longhorn-volsync-clone").dig("parameters", "nodeSelector").to_s.split(",")
copy_nodes = longhorn.select { |d| d["kind"] == "Node" && (clone_selector - d.dig("spec", "tags").to_a).empty? }
                     .map { |d| d.dig("metadata", "name") }.sort
check(!clone_selector.empty? && copy_nodes == %w[metal2 metal3],
      "longhorn-volsync-clone must select Longhorn node tags carried by metal2 and metal3 only, " \
      "found selector #{clone_selector} on #{copy_nodes}")

openfi_sources = render("apps/openfi").select { |d| d["kind"] == "ReplicationSource" }
restic_sources = backup_sources + openfi_sources
{"immich" => "immich-postgres-data-v18", "paperless" => "paperless-data", "openfi" => "openfi-data"}.each do |namespace, pvc|
  source = restic_sources.find { |s| s.dig("metadata", "namespace") == namespace && s.dig("metadata", "name") == pvc }
  restic = source&.dig("spec", "restic").to_h
  check(source&.dig("spec", "sourcePVC") == pvc && restic["repository"] == "#{pvc}-volsync-restic" &&
        restic["copyMethod"] == "Snapshot",
        "#{namespace}/#{pvc} must keep backing up a point-in-time copy of its claim into its existing repository")
end
restic_sources.each do |source|
  name = source.fetch("metadata").values_at("namespace", "name").join("/")
  restic = source.dig("spec", "restic")
  check(restic["cacheStorageClassName"] == "longhorn-volsync-clone",
        "#{name} must keep its Restic cache on longhorn-volsync-clone, found #{restic['cacheStorageClassName'].inspect}")
  next unless restic["copyMethod"] == "Snapshot"

  node_affinity = restic.dig("moverAffinity", "nodeAffinity").to_h
  terms = node_affinity.dig("requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms").to_a
  hosts_by_term = terms.map do |term|
    term["matchExpressions"].to_a.find { |e| e["key"] == "kubernetes.io/hostname" && e["operator"] == "In" }&.fetch("values", nil).to_a
  end
  check(hosts_by_term.none?(&:empty?) && hosts_by_term.flatten.uniq.sort == copy_nodes &&
        node_affinity["preferredDuringSchedulingIgnoredDuringExecution"].to_a.empty?,
        "#{name} mover must require one of #{copy_nodes} with no legacy preferences, found #{node_affinity.inspect}")
end
# Frigate writes most of the cluster's Longhorn data, and one rebuild of its
# copy onto metal1 stalled etcd (NODE-008). Its claim's class must keep two
# copies on metal2 and metal3 only. Argo CD applies a node's tag list whole, so
# the tag must stay in Git.
frigate_media_class = longhorn.find do |d|
  d["kind"] == "StorageClass" && d.dig("metadata", "name") == frigate_media_claim&.dig("spec", "storageClassName")
end
frigate_class_selector = frigate_media_class&.dig("parameters", "nodeSelector").to_s.split(",")
frigate_copy_nodes = longhorn.select { |d| d["kind"] == "Node" && (frigate_class_selector - d.dig("spec", "tags").to_a).empty? }
                             .map { |d| d.dig("metadata", "name") }.sort
check(frigate_media_class&.dig("parameters", "numberOfReplicas") == "2" &&
      !frigate_class_selector.empty? && frigate_copy_nodes == %w[metal2 metal3],
      "Frigate media claim #{frigate_media_claim_name.inspect} must use a two-copy Longhorn class selecting " \
      "node tags carried by metal2 and metal3 only, found selector #{frigate_class_selector} on #{frigate_copy_nodes}")
puts "VolSync backup copy checks passed."

# Kyverno spends about 2 s on each rollout portal key an image fails, and its
# image webhook fails closed at 10 s. With only the pinned and previous
# releases' keys, an image neither signed, such as a release whose key has not
# synced yet, is still answered in about 4 s.
image_signatures = render("system/kyverno").find do |d|
  d["kind"] == "ImageValidatingPolicy" && d.dig("metadata", "name") == "audit-freshlab-image-signatures"
end
portal_keys = image_signatures.dig("spec", "attestors").map { |a| a["name"] }.grep(/\Arolloutportal/)
check(portal_keys.size.between?(1, 2),
      "audit-freshlab-image-signatures must keep only the pinned and previous rollout portal releases' keys, found #{portal_keys}")
puts "Kyverno image signature checks passed."
