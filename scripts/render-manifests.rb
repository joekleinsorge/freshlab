#!/usr/bin/env ruby
# Render the same top-level component directories used by the root ApplicationSet.
require "fileutils"
require "json"
require "open3"
require "yaml"

def command(*args)
  output, status = Open3.capture2(*args)
  raise "Command failed: #{args.join(' ')}" unless status.success?
  output
end

# raw.githubusercontent.com intermittently answers one request in a run with
# HTTP 503 while the rest succeed. curl retries timeouts and 408, 429, 500,
# 502, 503 and 504 answers after 1, 2, 4, 8 and 16 seconds, or after the
# server's Retry-After.
def download(url)
  command("curl", "--fail", "--silent", "--show-error", "--location",
          "--connect-timeout", "10", "--max-time", "60", "--retry", "5", url)
end

def documents(text)
  YAML.load_stream(text).compact.flat_map do |doc|
    raise "Expected a Kubernetes object" unless doc.is_a?(Hash)
    doc["kind"] == "List" ? doc.fetch("items") : [doc]
  end
end

def json_schema(value, composed = false)
  case value
  when Hash
    result = value.to_h do |key, child|
      converted = if %w[properties patternProperties definitions $defs].include?(key)
                    child.to_h { |name, schema| [name, json_schema(schema)] }
                  else
                    json_schema(child, %w[anyOf oneOf allOf not].include?(key))
                  end
      [key, converted]
    end
    if result["nullable"] == true && result["type"]
      result["type"] = [result["type"], "null"].flatten.uniq
    end
    if result["x-kubernetes-int-or-string"] == true && !result["anyOf"]
      result["anyOf"] = [{"type" => "integer"}, {"type" => "string"}]
    end
    if result["properties"] && !composed && result["x-kubernetes-preserve-unknown-fields"] != true
      result["additionalProperties"] = false unless result.key?("additionalProperties")
    end
    result
  when Array
    value.map { |child| json_schema(child, composed) }
  else
    value
  end
end

def workflow_resources(doc)
  return [] unless %w[CronWorkflow WorkflowTemplate ClusterWorkflowTemplate].include?(doc["kind"])
  spec = doc.dig("spec", "workflowSpec") || doc.fetch("spec")
  examples = {"namespace" => "validation", "source-pvc" => "validation-source",
              "restore-pvc" => "validation-restore", "capacity" => "1Gi"}
  params = (spec.dig("arguments", "parameters") || []).to_h do |p|
    [p.fetch("name"), p.fetch("value", examples[p["name"]])]
  end
  (spec["templates"] || []).flat_map do |template|
    resource = template["resource"]
    next [] unless resource && resource["manifest"] && resource["action"] != "delete"
    expanded = resource["manifest"].gsub(/\{\{workflow.parameters.([^}]+)\}\}/) do
      params.fetch(Regexp.last_match(1)) { raise "No validation example for workflow parameter" }.to_s
    end.gsub("{{workflow.name}}", "freshlab-validation")
    raise "Unresolved workflow resource substitution" if expanded.include?("{{")
    documents(expanded)
  end
end

def write_schemas(crds, output)
  FileUtils.mkdir_p("#{output}/schemas")
  crds.select { |d| d["kind"] == "CustomResourceDefinition" }.each do |crd|
    spec = crd.fetch("spec")
    spec.fetch("versions").each do |version|
      schema = version.dig("schema", "openAPIV3Schema")
      next unless schema
      # Kubernetes implicitly accepts these envelope fields even when a CRD
      # (for example Istio Telemetry) omits them from its structural schema.
      schema = schema.merge("properties" => {
        "apiVersion" => {"type" => "string"}, "kind" => {"type" => "string"},
        "metadata" => {"type" => "object"}
      }.merge(schema.fetch("properties", {})))
      file = "#{output}/schemas/#{spec.fetch('group')}-#{spec.fetch('names').fetch('kind').downcase}-#{version.fetch('name')}.json"
      File.write(file, JSON.generate(json_schema(schema)))
    end
  end
end

def dependency_crds(archive)
  crds = documents(command("helm", "show", "crds", archive))
  chart = YAML.safe_load(command("helm", "show", "chart", archive))
  if chart["name"] == "argo-workflows"
    # This chart installs full schemas from an installer image rather than
    # rendering CRDs. Fetch schemas from the matching pinned release tag.
    version = chart.fetch("appVersion")
    raise "Unexpected Argo release tag" unless version.match?(/\Av[0-9]+\.[0-9]+\.[0-9]+\z/)
    %w[clusterworkflowtemplates cronworkflows workflowartifactgctasks workfloweventbindings
       workflows workflowtaskresults workflowtasksets workflowtemplates].each do |plural|
      url = "https://raw.githubusercontent.com/argoproj/argo-workflows/#{version}/manifests/base/crds/full/argoproj.io_#{plural}.yaml"
      crds.concat(documents(download(url)))
    end
  end
  crds
end

SKIP_SCHEMA_VALIDATION = %w[immich].freeze

def render(root, output)
  FileUtils.mkdir_p(["#{output}/resources", "#{output}/schemas"])
  crds = []
  # Cilium is installed by Ansible rather than the root ApplicationSet.
  cilium_version = YAML.load_file("#{root}/metal/roles/cilium/defaults/main.yml").fetch("cilium_version")
  raise "Unexpected Cilium version" unless cilium_version.match?(/\A[0-9]+\.[0-9]+\.[0-9]+\z/)
  url = "https://raw.githubusercontent.com/cilium/cilium/v#{cilium_version}/pkg/k8s/apis/cilium.io/client/crds/v2/ciliumnetworkpolicies.yaml"
  crds.concat(documents(download(url)))
  %w[system platform apps global].each do |layer|
    Dir.glob("#{root}/#{layer}/*").select { |p| File.directory?(p) }.sort.each do |path|
      name = File.basename(path)
      if File.file?("#{path}/Chart.yaml")
        # Dependency builds remove outdated archives. Validate in scratch space
        # so a read-only check cannot delete vendored files from the worktree.
        source = path
        path = "#{output}/charts/#{layer}/#{name}"
        FileUtils.mkdir_p(File.dirname(path))
        FileUtils.cp_r(source, path)
        command("#{root}/scripts/helm-dependencies", path)
        # Mirror the ApplicationSet's skipSchemaValidation templatePatch: these
        # charts $ref schemas by URL, which Helm >= 4.3.3 refuses to resolve.
        schema_flags = SKIP_SCHEMA_VALIDATION.include?(name) ? ["--skip-schema-validation"] : []
        command("helm", "lint", path, *schema_flags)
        docs = documents(command("helm", "template", name, path, "--namespace", name, "--include-crds", *schema_flags))
        if path.end_with?("/system/gateway-api-crds")
          crds.concat(documents(command("helm", "template", "schemas", path,
                                        "--set", "gateway-api-crds.enabled=true", "--include-crds")))
        end
        # Some installed CRDs are shipped by a disabled bootstrap dependency.
        Dir.glob("#{path}/charts/*.tgz").each do |archive|
          crds.concat(dependency_crds(archive))
        end
      elsif %w[kustomization.yaml kustomization.yml Kustomization].any? { |f| File.file?("#{path}/#{f}") }
        docs = documents(command("kubectl", "kustomize", path))
      else
        docs = Dir.glob("#{path}/*.{yaml,yml,json}").sort.reject { |f| File.basename(f) == "values.yaml" }
                  .flat_map { |f| documents(File.read(f)) }
      end
      docs.concat(docs.flat_map { |doc| workflow_resources(doc) })
      docs.each do |doc|
        raise "Missing apiVersion/kind in #{path}" unless doc["apiVersion"] && doc["kind"]
      end
      crds.concat(docs.select { |d| d["kind"] == "CustomResourceDefinition" })
      File.write("#{output}/resources/#{layer}-#{name}.yaml", docs.map(&:to_yaml).join)
    end
  end
  write_schemas(crds, output)
  # The standard kubeconform schema collection omits CRDs themselves. Use
  # Kubernetes' pinned OpenAPI definition, including its referenced components.
  url = "https://raw.githubusercontent.com/kubernetes/kubernetes/v1.36.0/api/openapi-spec/v3/apis__apiextensions.k8s.io__v1_openapi.json"
  openapi = JSON.parse(download(url))
  # controller-gen emits null for these unset runtime fields. The API accepts
  # their Go zero values, but its OpenAPI document does not express nullability.
  components = openapi.fetch("components")
  {
    "io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta" => ["creationTimestamp"],
    "io.k8s.apiextensions-apiserver.pkg.apis.apiextensions.v1.CustomResourceDefinitionStatus" => ["conditions", "storedVersions"]
  }.each do |name, fields|
    fields.each { |field| components.fetch("schemas").fetch(name).fetch("properties").fetch(field)["nullable"] = true }
  end
  # creationTimestamp uses an allOf reference rather than a direct type.
  components.fetch("schemas").fetch("io.k8s.apimachinery.pkg.apis.meta.v1.Time")["nullable"] = true
  schema = {"$ref" => "#/components/schemas/io.k8s.apiextensions-apiserver.pkg.apis.apiextensions.v1.CustomResourceDefinition",
            "components" => components}
  File.write("#{output}/schemas/apiextensions.k8s.io-customresourcedefinition-v1.json", JSON.generate(json_schema(schema)))
end

if $PROGRAM_NAME == __FILE__
  abort "Usage: render-manifests.rb OUTPUT_DIRECTORY" unless ARGV.length == 1
  render(File.expand_path("..", __dir__), File.expand_path(ARGV[0]))
end
