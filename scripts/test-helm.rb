require "open3"
require "yaml"

def render(*overrides)
  Open3.capture3("helm", "template", "k8shark", "helm/k8shark", *overrides)
end

def chart(*overrides)
  output, errors, status = render(*overrides)
  abort errors unless status.success?
  YAML.load_stream(output).compact
end

def pod(documents, name)
  documents.find { |doc| doc.dig("metadata", "name") == name && doc.dig("spec", "template") }
           .fetch("spec").fetch("template").fetch("spec")
end

def check(condition, message)
  abort message unless condition
end

defaults = chart
hub = pod(defaults, "k8shark-hub")
container = hub.fetch("containers").first
check(container.fetch("args").none? { |arg| arg.start_with?("--export-file=") }, "file export should be opt-in")
check(hub.fetch("volumes", []).none? { |volume| volume["name"] == "export" }, "default hub must not allocate an export volume")

check(container.fetch("args").none? { |arg| arg.start_with?("--appsec-") }, "AppSec must be off by default")
check(container.fetch("env", []).none? { |var| var["name"] == "K8SHARK_APPSEC_API_KEY" }, "disabled AppSec must not read a Secret")
appsec = chart("--set", "crowdsec.appsec.enabled=true,crowdsec.appsec.apiKeySecret.name=mirror-key,crowdsec.appsec.apiKeySecret.key=value",
               "--set", "crowdsec.appsec.ratePerSecond=7,crowdsec.appsec.maxConcurrency=3,crowdsec.appsec.maxBodyBytes=0,crowdsec.appsec.timeout=750ms",
               "--set-string", 'crowdsec.appsec.url=http://appsec.crowdsec:7422/check,crowdsec.appsec.filter=dst.namespace == shop')
container = pod(appsec, "k8shark-hub").fetch("containers").first
args = ["--appsec-url=http://appsec.crowdsec:7422/check", "--appsec-filter=dst.namespace == shop",
        "--appsec-rate-per-second=7", "--appsec-max-concurrency=3", "--appsec-max-body-bytes=0", "--appsec-timeout=750ms"]
check(container.fetch("args").grep(/\A--appsec-/) == args, "AppSec arguments must preserve overrides without a key literal")
env = container.fetch("env").find { |var| var["name"] == "K8SHARK_APPSEC_API_KEY" }
check(env == { "name" => "K8SHARK_APPSEC_API_KEY", "valueFrom" => { "secretKeyRef" => { "name" => "mirror-key", "key" => "value" } } },
      "AppSec must use the existing Secret through a hub environment variable")
_, errors, status = render("--set", "crowdsec.appsec.enabled=true")
check(!status.success? && errors.include?("crowdsec.appsec.apiKeySecret.name is required"), "enabled AppSec without a key Secret should fail rendering")

path = "/var/lib/k8shark/export/entries.jsonl"
hub = pod(chart("--set-string", "hub.export.file=#{path}",
                "--set", "hub.tls.enabled=true,hub.tls.secretName=hub-cert",
                "--set", "cilium.hubble.enabled=true,cilium.hubble.tls.enabled=true,cilium.hubble.tls.secretName=relay-cert"),
          "k8shark-hub")
container = hub.fetch("containers").first
check(container.fetch("args").include?("--export-file=#{path}"), "missing file export argument")
check(container.dig("securityContext", "readOnlyRootFilesystem"), "file export must not make the root filesystem writable")
check(hub.dig("securityContext", "fsGroup") == hub.dig("securityContext", "runAsUser"), "export volume must be writable by the non-root hub")
mounts = container.fetch("volumeMounts").to_h { |mount| [mount.fetch("name"), mount] }
check(mounts.fetch("export")["mountPath"] == File.dirname(path) && !mounts.fetch("export")["readOnly"], "missing writable export mount")
check(mounts.fetch("tls")["readOnly"] && mounts.fetch("hubble-tls")["readOnly"], "file export must preserve both TLS mounts")
check(hub.fetch("volumes").any? { |volume| volume == { "name" => "export", "emptyDir" => {} } }, "missing export emptyDir")

_, errors, status = render("--set-string", "hub.export.file=/entries.jsonl")
check(!status.success? && errors.include?("hub.export.file must be a file directly under"), "unsafe export path should fail rendering")

worker = pod(defaults, "k8shark-worker")
check(!worker.key?("priorityClassName") && worker["terminationGracePeriodSeconds"] == 10, "unexpected worker scheduling defaults")
hub_priority = chart("--set", "priorityClassName=hub-priority")
check(pod(hub_priority, "k8shark-hub")["priorityClassName"] == "hub-priority", "missing hub priority class")
check(!pod(hub_priority, "k8shark-worker").key?("priorityClassName"), "hub priority class must not affect workers")
custom = chart("--set", "worker.priorityClassName=system-node-critical,worker.terminationGracePeriodSeconds=0")
worker = pod(custom, "k8shark-worker")
check(worker["priorityClassName"] == "system-node-critical" && worker["terminationGracePeriodSeconds"] == 0, "missing worker overrides")
check(!pod(custom, "k8shark-hub").key?("priorityClassName"), "worker priority class must not affect the hub")

json = chart("--set", "logFormat=json")
%w[k8shark-hub k8shark-worker].each do |name|
  default_args = pod(defaults, name).fetch("containers").first.fetch("args")
  check(default_args.none? { |arg| arg.start_with?("--log-format=") }, "#{name} should leave the default text format to the binary")
  json_args = pod(json, name).fetch("containers").first.fetch("args")
  check(json_args.include?("--log-format=json"), "#{name} is missing the JSON log format flag")
end
_, errors, status = render("--set", "logFormat=yaml")
check(!status.success? && errors.include?("logFormat must be text or json"), "invalid log format should fail rendering")
