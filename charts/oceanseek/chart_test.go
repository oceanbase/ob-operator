/*
Copyright (c) 2026 OceanBase
ob-operator is licensed under Mulan PSL v2.
You can use this software according to the terms and conditions of the Mulan PSL v2.
You may obtain a copy of Mulan PSL v2 at:
         http://license.coscl.org.cn/MulanPSL2
THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
See the Mulan PSL v2 for more details.
*/

package oceanseek_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	rbacv1 "k8s.io/api/rbac/v1"
)

type manifest map[string]interface{}

func render(t *testing.T, values map[string]interface{}) ([]manifest, string, error) {
	t.Helper()
	helm := os.Getenv("HELM_BINARY")
	if helm == "" {
		helm = "helm"
	}
	file := filepath.Join(t.TempDir(), "values.json")
	data, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(helm, "template", "qa", ".", "-n", "qa-ns", "-f", "testdata/release-images.yaml", "-f", file).CombinedOutput()
	if err != nil {
		return nil, string(output), err
	}
	var docs []manifest
	d := yaml.NewDecoder(bytes.NewReader(output))
	for {
		var doc manifest
		if err := d.Decode(&doc); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		if len(doc) != 0 {
			docs = append(docs, doc)
		}
	}
	return docs, string(output), nil
}

func field(m manifest, keys ...string) interface{} {
	var value interface{} = map[string]interface{}(m)
	for _, key := range keys {
		switch object := value.(type) {
		case map[string]interface{}:
			value = object[key]
		case manifest:
			value = object[key]
		default:
			return nil
		}
	}
	return value
}

func find(t *testing.T, docs []manifest, kind, name string) manifest {
	t.Helper()
	for _, doc := range docs {
		if doc["kind"] == kind && field(doc, "metadata", "name") == name {
			return doc
		}
	}
	t.Fatalf("missing %s/%s", kind, name)
	return nil
}

func TestStagesAndRetention(t *testing.T) {
	for _, stage := range []string{"storage", "logservice", "cluster"} {
		t.Run(stage, func(t *testing.T) {
			docs, output, err := render(t, map[string]interface{}{"obproxy": map[string]interface{}{"enabled": false}, "stage": stage, "native": map[string]interface{}{"enabled": false}, "dashboard": map[string]interface{}{"enabled": false}})
			if err != nil {
				t.Fatalf("render: %v\n%s", err, output)
			}
			counts := map[string]int{}
			for _, doc := range docs {
				kind := doc["kind"].(string)
				if field(doc, "metadata", "annotations", "helm.sh/hook") == "pre-delete" {
					continue
				}
				counts[kind]++
				if field(doc, "metadata", "namespace") != "qa-ns" {
					t.Fatalf("wrong namespace: %v", doc["metadata"])
				}
				if kind == "Service" && field(doc, "metadata", "name") == "qa-sql" {
					if field(doc, "metadata", "annotations", "helm.sh/resource-policy") == "keep" {
						t.Fatal("SQL access Service should be removed on uninstall")
					}
					continue
				}
				switch kind {
				case "Secret", "PersistentVolumeClaim", "StatefulSet", "Service", "ServiceAccount", "OBCluster", "OBLogServiceCluster":
					if field(doc, "metadata", "annotations", "helm.sh/resource-policy") != "keep" {
						t.Fatalf("%s lacks retention", kind)
					}
					if field(doc, "metadata", "ownerReferences") != nil {
						t.Fatalf("%s must not have a garbage-collection owner", kind)
					}
				}
			}
			if counts["StatefulSet"] != 1 || counts["PersistentVolumeClaim"] != 1 || counts["Secret"] != 3 || counts["Job"] != 1 {
				t.Fatalf("unexpected infrastructure: %v", counts)
			}
			wantLS, wantOB := 0, 0
			if stage != "storage" {
				wantLS = 1
			}
			if stage == "cluster" {
				wantOB = 1
				ob := find(t, docs, "OBCluster", "qa-ob")
				if field(ob, "spec", "deploymentMode") != "shared_storage" || field(ob, "spec", "logServiceRef", "name") != "qa-ls" {
					t.Fatal("SS/reference wiring is broken")
				}
				if field(ob, "spec", "sharedStorageInfo", "secretRef", "name") != "qa-storage" {
					t.Fatal("Observer must use business credentials")
				}
			}
			if counts["OBLogServiceCluster"] != wantLS || counts["OBCluster"] != wantOB {
				t.Fatalf("incorrect stage ordering: %v", counts)
			}
			sts := find(t, docs, "StatefulSet", "qa-minio")
			if field(sts, "spec", "template", "spec", "automountServiceAccountToken") != false {
				t.Fatal("MinIO must not receive Kubernetes credentials")
			}
			if field(sts, "spec", "updateStrategy", "type") != "OnDelete" {
				t.Fatal("MinIO upgrades must be explicitly planned")
			}
			if field(find(t, docs, "Service", "qa-minio"), "spec", "type") != "ClusterIP" {
				t.Fatal("MinIO must not open public ports")
			}
		})
	}
}

func TestUninstallHookIsLimitedToReleaseClusters(t *testing.T) {
	docs, output, err := render(t, nil)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, output)
	}
	for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding", "Job"} {
		obj := find(t, docs, kind, "qa-uninstall")
		if field(obj, "metadata", "annotations", "helm.sh/hook") != "pre-delete" ||
			field(obj, "metadata", "annotations", "helm.sh/hook-delete-policy") != "before-hook-creation,hook-succeeded" {
			t.Fatalf("unexpected uninstall hook on %s: %v", kind, obj["metadata"])
		}
	}
	var role rbacv1.Role
	decodeScheduledObject(t, find(t, docs, "Role", "qa-uninstall"), &role)
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"oceanbase.oceanbase.com"}, Resources: []string{"obclusters"}, ResourceNames: []string{"qa-ob"}, Verbs: []string{"get", "delete"}},
		{APIGroups: []string{"oceanbase.oceanbase.com"}, Resources: []string{"oblogserviceclusters"}, ResourceNames: []string{"qa-ls"}, Verbs: []string{"get", "delete"}},
	}
	if !reflect.DeepEqual(role.Rules, want) {
		t.Fatalf("unexpected uninstall permissions: %+v", role.Rules)
	}
}

func TestExternalMinIOAndUserOwnedResources(t *testing.T) {
	values := map[string]interface{}{
		"minio":         map[string]interface{}{"enabled": false},
		"obproxy":       map[string]interface{}{"enabled": false},
		"stage":         "cluster",
		"dashboard":     map[string]interface{}{"enabled": false},
		"objectStorage": map[string]interface{}{"mode": "external", "endpoint": "https://minio.example.com:9000", "existingSecret": "external-s3"},
		"observer":      map[string]interface{}{"rootExistingSecret": "db-root"},
	}
	docs, output, err := render(t, values)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, output)
	}
	for _, doc := range docs {
		if doc["kind"] == "Service" && field(doc, "metadata", "name") == "qa-sql" {
			continue
		}
		switch doc["kind"] {
		case "StatefulSet", "PersistentVolumeClaim", "Service", "Secret":
			t.Fatalf("external mode must not own storage or supplied Secrets: %v", doc["kind"])
		}
	}
	for _, kindName := range [][3]string{{"OBCluster", "qa-ob", "sharedStorageInfo"}, {"OBLogServiceCluster", "qa-ls", "objectStoreUrl"}} {
		cr := find(t, docs, kindName[0], kindName[1])
		if field(cr, "spec", kindName[2], "secretRef", "name") != "external-s3" {
			t.Fatal("external credential reference is broken")
		}
		url := field(cr, "spec", kindName[2], "bucketURL").(string)
		if !strings.Contains(url, "host=https://minio.example.com:9000&s3_region=us-east-1") {
			t.Fatalf("bad external URL %s", url)
		}
	}
}

func TestExistingClaimAndRootSecretAreNotOwned(t *testing.T) {
	docs, output, err := render(t, map[string]interface{}{"dashboard": map[string]interface{}{"enabled": false}, "minio": map[string]interface{}{"existingClaim": "storage-pvc", "rootExistingSecret": "storage-root"}})
	if err != nil {
		t.Fatalf("render: %v\n%s", err, output)
	}
	for _, doc := range docs {
		if doc["kind"] == "PersistentVolumeClaim" || field(doc, "metadata", "name") == "storage-root" {
			t.Fatal("must not adopt user-owned storage or credentials")
		}
	}
	if !strings.Contains(output, "claimName: storage-pvc") || !strings.Contains(output, "name: storage-root") {
		t.Fatal("missing references to existing storage")
	}
}

func TestRejectInvalidConfiguration(t *testing.T) {
	cases := map[string]map[string]interface{}{
		"external-no-secret": {"minio": map[string]interface{}{"enabled": false},
			"objectStorage": map[string]interface{}{"mode": "external", "endpoint": "http://minio:9000"}},
		"external-no-endpoint": {"minio": map[string]interface{}{"enabled": false},
			"objectStorage": map[string]interface{}{"mode": "external", "existingSecret": "creds"}},
		"bad-mode":            {"objectStorage": map[string]interface{}{"mode": "typo"}},
		"url-query":           {"objectStorage": map[string]interface{}{"endpoint": "http://minio:9000?access_key=SECRET"}},
		"url-credentials":     {"objectStorage": map[string]interface{}{"endpoint": "http://user:SECRET@minio:9000"}},
		"url-shell":           {"objectStorage": map[string]interface{}{"endpoint": "http://minio/$(id)"}},
		"bad-bucket":          {"objectStorage": map[string]interface{}{"dataBucket": "bucket\"bad"}},
		"same-bucket":         {"objectStorage": map[string]interface{}{"dataBucket": "same", "logBucket": "same"}},
		"inline-creds":        {"objectStorage": map[string]interface{}{"access_key": "SECRET"}},
		"latest":              {"minio": map[string]interface{}{"image": "minio/minio:latest"}},
		"untagged":            {"minio": map[string]interface{}{"image": "minio/minio"}},
		"empty-topology":      {"logService": map[string]interface{}{"topology": []interface{}{}}},
		"zero-replicas":       {"logService": map[string]interface{}{"topology": []interface{}{map[string]interface{}{"zone": "zone1", "replica": 0}}}},
		"duplicate-zones":     {"logService": map[string]interface{}{"topology": []interface{}{map[string]interface{}{"zone": "z1", "replica": 1}, map[string]interface{}{"zone": "z1", "replica": 1}}}},
		"short-deadline":      {"initialization": map[string]interface{}{"deadlineSeconds": 0}},
		"disable-persistence": {"minio": map[string]interface{}{"persistence": false}},
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := render(t, values); err == nil {
				t.Fatal("unsafe configuration was accepted")
			}
		})
	}
}

func TestStorageInitializationScript(t *testing.T) {
	docs, output, err := render(t, map[string]interface{}{})
	if err != nil {
		t.Fatalf("render: %v\n%s", err, output)
	}
	script := field(find(t, docs, "ConfigMap", "qa-storage-init"), "data", "initialize.sh").(string)
	for _, want := range []string{"set -eu", "umask 077", "mc ready", "--ignore-existing", "if [ \"$MODE\" = bundled ]", "s3:ListBucketMultipartUploads"} {
		if !strings.Contains(script, want) {
			t.Fatalf("initialization lacks %q", want)
		}
	}
	for _, forbidden := range []string{"set -x", "--insecure", "mc rb", "mc rm", "s3:*", "s3:ListAllMyBuckets", "eval "} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("unsafe initialization: %q", forbidden)
		}
	}
	cmd := exec.Command("sh", "-n")
	cmd.Stdin = strings.NewReader(script)
	if result, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("initialization script syntax: %v %s", err, result)
	}
}

func TestLogServiceBootstrapRequiresThreeNodes(t *testing.T) {
	for _, replicas := range []int{1, 2, 3, 4} {
		values := map[string]interface{}{"logService": map[string]interface{}{"topology": []interface{}{map[string]interface{}{"zone": "zone1", "replica": replicas}}}}
		_, output, err := render(t, values)
		if replicas == 3 && err != nil {
			t.Fatalf("three-node bootstrap rejected: %v %s", err, output)
		}
		if replicas != 3 && (err == nil || !strings.Contains(output, "bootstrap requires exactly 3 nodes")) {
			t.Fatalf("invalid initial node count %d accepted: %v %s", replicas, err, output)
		}
	}
}

func TestInstallScriptArgumentSafety(t *testing.T) {
	for _, args := range [][]string{
		{}, {"UPPER", "qa"}, {"qa", "bad/namespace"}, {"qa", "qa", "--atomic"}, {"qa", "qa", "--force"}, {"qa", "qa", "--cleanup-on-fail"}, {"qa", "qa", "-f"},
	} {
		cmd := exec.Command("bash", append([]string{"install.sh"}, args...)...)
		if result, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("unsafe arguments accepted: %v %s", args, result)
		}
	}
}

// Sharing a PVC with differently labelled job pods breaks downloads on SELinux
// Enforcing hosts even when the archive has normal Unix ownership/permissions.
func TestDashboardSharedVolumeSELinux(t *testing.T) {
	for _, level := range []string{"s0", "s0:c123,c456", ""} {
		t.Run(strings.ReplaceAll(level, ",", "_"), func(t *testing.T) {
			values := map[string]interface{}{}
			if level != "s0" {
				values["dashboard"] = map[string]interface{}{"sharedVolume": map[string]interface{}{"seLinuxLevel": level}}
			}
			docs, output, err := render(t, values)
			if err != nil {
				t.Fatalf("render: %v\n%s", err, output)
			}
			deployment := find(t, docs, "Deployment", "oceanbase-dashboard-qa")
			pod := field(deployment, "spec", "template", "spec").(manifest)
			check := func(spec manifest) {
				t.Helper()
				got := field(spec, "securityContext", "seLinuxOptions", "level")
				if level == "" {
					if got != nil {
						t.Fatalf("unexpected explicit SELinux level: %v", got)
					}
					return
				}
				if got != level {
					t.Fatalf("shared volume consumer level = %v, want %q", got, level)
				}
			}
			check(pod)
			cleanupFound, envFound := false, false
			for _, doc := range docs {
				if doc["kind"] == "CronJob" {
					check(field(doc, "spec", "jobTemplate", "spec", "template", "spec").(manifest))
					cleanupFound = true
				}
			}
			for _, container := range pod["containers"].([]interface{}) {
				c := container.(manifest)
				if c["name"] != "dashboard" {
					continue
				}
				for _, e := range c["env"].([]interface{}) {
					env := e.(manifest)
					if env["name"] == "SHARED_VOLUME_SELINUX_LEVEL" {
						if env["value"] != level {
							t.Fatalf("runtime job level differs: %v", env)
						}
						envFound = true
					}
				}
			}
			if !cleanupFound || !envFound {
				t.Fatal("missing cleanup or diagnostic job SELinux configuration")
			}
		})
	}
}

func TestDatabaseMonitor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[string]interface{}
		image  string
	}{
		{"default", map[string]interface{}{}, "quay.io/oceanbase/obagent:4.2.6-100000152026051118"},
		{"override", map[string]interface{}{"monitor": map[string]interface{}{"image": "mirror/obagent:qa"}}, "mirror/obagent:qa"},
		{"disabled", map[string]interface{}{"monitor": map[string]interface{}{"enabled": false}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs, output, err := render(t, tc.values)
			if err != nil {
				t.Fatalf("render: %v\n%s", err, output)
			}
			cluster := find(t, docs, "OBCluster", "qa-ob")
			if tc.image == "" {
				if field(cluster, "spec", "monitor") != nil {
					t.Fatal("disabled monitor is present")
				}
				return
			}
			if field(cluster, "spec", "monitor", "image") != tc.image ||
				field(cluster, "spec", "monitor", "resource", "memory") != "512Mi" {
				t.Fatalf("unexpected monitor: %v", field(cluster, "spec", "monitor"))
			}
		})
	}
}

func TestObserverSyslogFileCount(t *testing.T) {
	for _, tc := range []struct{ name, size, override, want string }{
		// Let the webhook set defaults without replacing an existing CR's parameter list.
		{"operator sizes default volume", "10Gi", "", ""},
		{"preserve explicit", "10Gi", "12", "12"},
		{"operator sizes larger volumes", "20Gi", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observer := map[string]interface{}{"logSize": tc.size}
			if tc.override != "" {
				observer["parameters"] = []manifest{{"name": "max_syslog_file_count", "value": tc.override}}
			}
			docs, output, err := render(t, map[string]interface{}{"observer": observer})
			if err != nil {
				t.Fatalf("render: %v\n%s", err, output)
			}
			params := field(find(t, docs, "OBCluster", "qa-ob"), "spec", "parameters").([]interface{})
			var counts []string
			for _, param := range params {
				p := param.(manifest)
				if p["name"] == "max_syslog_file_count" {
					counts = append(counts, p["value"].(string))
				}
			}
			if strings.Join(counts, ",") != tc.want {
				t.Fatalf("got counts %v, want %q", counts, tc.want)
			}
		})
	}
}
