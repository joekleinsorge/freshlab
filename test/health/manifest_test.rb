require_relative "../../scripts/render-manifests"
require "tmpdir"

def check(condition, message)
  raise message unless condition
end

Dir.mktmpdir("freshlab-schema-test") do |directory|
  crd = {
    "kind" => "CustomResourceDefinition",
    "spec" => {"group" => "test.freshlab.dev", "names" => {"kind" => "Example"},
               "versions" => [{"name" => "v1", "schema" => {"openAPIV3Schema" => {
                 "type" => "object", "properties" => {
                   "spec" => {"type" => "object", "properties" => {
                     "replicas" => {"type" => "integer"},
                     "optional" => {"type" => "string", "nullable" => true},
                     "port" => {"x-kubernetes-int-or-string" => true},
                     # Property names must not be interpreted as schema keywords.
                     "type" => {"type" => "string"}, "nullable" => {"type" => "boolean"},
                     "routing" => {"type" => "object", "properties" => {
                       "selector" => {"type" => "string"}, "ingress" => {"type" => "boolean"}
                     }, "anyOf" => [{"properties" => {"ingress" => {"type" => "boolean"}},
                                     "required" => ["ingress"]}]},
                     "dynamic" => {"type" => "object", "x-kubernetes-preserve-unknown-fields" => true}
                   }}
                 }
               }}}]}
  }
  write_schemas([crd], directory)
  doc = {"apiVersion" => "test.freshlab.dev/v1", "kind" => "Example",
         "metadata" => {"name" => "test"}, "spec" => {"replicas" => 2, "optional" => nil,
                                                     "port" => "http", "dynamic" => {"anything" => true},
                                                     "type" => "example", "nullable" => false,
                                                     "routing" => {"selector" => "app", "ingress" => true}}}
  resource = "#{directory}/resource.yaml"
  args = ["kubeconform", "-strict", "-schema-location", "#{directory}/schemas/{{.Group}}-{{.ResourceKind}}-{{.ResourceAPIVersion}}.json", resource]
  File.write(resource, doc.to_yaml)
  check(system(*args), "Valid CR with implicit envelope, nullable, and int-or-string fields was rejected")
  doc["spec"]["replicas"] = "two"
  File.write(resource, doc.to_yaml)
  check(!system(*args, out: File::NULL, err: File::NULL), "Invalid custom-resource type was accepted")
  doc["spec"]["replicas"] = 2
  doc["spec"]["replicsa"] = 3
  File.write(resource, doc.to_yaml)
  check(!system(*args, out: File::NULL, err: File::NULL), "Unknown custom-resource field was accepted")
end

docs = documents(command("helm", "template", "argo-workflows-ops", "system/argo-workflows-ops", "-n", "argocd"))
drills = docs.select { |d| d["kind"] == "CronWorkflow" }
check(drills.length == 2, "Expected two declared application restore drills (Paperless, Immich)")
drills.each do |drill|
  resources = workflow_resources(drill)
  pvc = resources.find { |d| d["kind"] == "PersistentVolumeClaim" }
  job = resources.find { |d| d["kind"] == "Job" }
  destination = resources.find { |d| d["kind"] == "ReplicationDestination" }
  claim = pvc.dig("metadata", "name")
  check(claim == "freshlab-validation-data", "Restore claim must be unique to its workflow")
  check(destination.dig("spec", "restic", "destinationPVC") == claim, "Destination must use the disposable claim")
  mounted_claims = job.dig("spec", "template", "spec", "volumes").filter_map { |v| v.dig("persistentVolumeClaim", "claimName") }
  check(mounted_claims == [claim], "Validation Job must mount only the restored PVC")
  check(drill.dig("spec", "workflowSpec", "synchronization", "mutexes", 0, "name") == "freshlab-restore-drills",
        "All application drills must share one concurrency lock")
end
puts "Manifest schema and disposable-restore regression checks passed."
