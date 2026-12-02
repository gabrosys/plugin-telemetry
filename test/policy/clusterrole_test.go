package policy_test

import (
	"bytes"
	"errors"
	"io"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v4"
)

const rbacFile = "config/rbac.yaml"

type rule struct {
	APIGroups     []string `yaml:"apiGroups"`
	Resources     []string `yaml:"resources"`
	ResourceNames []string `yaml:"resourceNames"`
	Verbs         []string `yaml:"verbs"`
}

type manifest struct {
	Kind      string `yaml:"kind"`
	Namespace string `yaml:"namespace"`
	Metadata  struct {
		Name        string            `yaml:"name"`
		Namespace   string            `yaml:"namespace"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
	ConfigMapGenerator []struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"configMapGenerator"`
	Spec struct {
		MatchConditions []struct {
			Name       string `yaml:"name"`
			Expression string `yaml:"expression"`
		} `yaml:"matchConditions"`
		Validations []struct {
			Message string `yaml:"message"`
		} `yaml:"validations"`
	} `yaml:"spec"`
	Rules   []rule `yaml:"rules"`
	RoleRef struct {
		Kind string `yaml:"kind"`
		Name string `yaml:"name"`
	} `yaml:"roleRef"`
	Subjects []struct {
		Kind      string `yaml:"kind"`
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"subjects"`
}

func readManifests(file string) []manifest {
	GinkgoHelper()

	var out []manifest
	dec := yaml.NewDecoder(bytes.NewReader(readRepoFile(file)))
	for {
		var m manifest
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			return out
		}
		Expect(err).NotTo(HaveOccurred(), "parse %s", file)
		out = append(out, m)
	}
}

// findAll returns every manifest of kind.
func findAll(manifests []manifest, kind string) []manifest {
	var out []manifest
	for _, m := range manifests {
		if m.Kind == kind {
			out = append(out, m)
		}
	}

	return out
}

func find(manifests []manifest, kind string) manifest {
	GinkgoHelper()

	for _, m := range manifests {
		if m.Kind == kind {
			return m
		}
	}
	Fail("no " + kind)

	return manifest{}
}

var _ = Describe("findAll", func() {
	It("returns every manifest of the kind, in order", func() {
		a, b := manifest{Kind: "Role"}, manifest{Kind: "Role"}
		a.Metadata.Name, b.Metadata.Name = "a", "b"
		in := []manifest{a, {Kind: "ClusterRole"}, b}

		Expect(findAll(in, "Role")).To(Equal([]manifest{a, b}))
		Expect(findAll(in, "Secret")).To(BeEmpty())
	})
})

var _ = Describe("the plugin ClusterRole", func() {
	var (
		role    manifest
		binding manifest
	)

	BeforeEach(func() {
		rbac := readManifests(rbacFile)
		role = find(rbac, "ClusterRole")
		binding = find(rbac, "ClusterRoleBinding")
	})

	It("grants exactly the documented rules and never serviceaccounts/token, escalate or bind", func() {
		readOnly := []string{"get", "list", "watch"}
		readWrite := []string{"get", "list", "watch", "create", "patch", "delete"}

		Expect(role.Metadata.Name).To(Equal("plugin-telemetry"))
		Expect(role.Rules).To(ConsistOf(
			rule{APIGroups: []string{"postgresql.cnpg.io"}, Resources: []string{"clusters"}, Verbs: readOnly},
			rule{
				APIGroups: []string{"telemetry.gabrosys.github.io"},
				Resources: []string{"telemetryexporters", "metricquerysets", "eventquerysets"}, Verbs: readOnly,
			},
			rule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: readOnly},
			rule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: readWrite},
			rule{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, Verbs: readWrite},
			rule{
				APIGroups: []string{"rbac.authorization.k8s.io"},
				Resources: []string{"roles", "rolebindings"}, Verbs: readWrite,
			},
		))

		for _, r := range role.Rules {
			Expect(r.Resources).NotTo(ContainElement("serviceaccounts/token"))
			Expect(r.Verbs).NotTo(ContainElements("escalate"))
			Expect(r.Verbs).NotTo(ContainElements("bind"))
			Expect(r.Verbs).NotTo(ContainElements("*"))
			Expect(r.Resources).NotTo(ContainElements("*"))
		}
	})

	It("grants get, list and watch on eventquerysets and nothing more on it", func() {
		var verbs []string
		for _, r := range role.Rules {
			if slices.Contains(r.Resources, "eventquerysets") {
				Expect(r.APIGroups).To(Equal([]string{"telemetry.gabrosys.github.io"}))
				Expect(r.ResourceNames).To(BeEmpty())
				verbs = append(verbs, r.Verbs...)
			}
		}

		Expect(verbs).To(ConsistOf("get", "list", "watch"))
	})

	It("holds one ClusterRole, and none grants serviceaccounts/token, escalate, bind or *", func() {
		rbac := readManifests(rbacFile)

		roles := findAll(rbac, "ClusterRole")
		Expect(roles).To(HaveLen(1))
		for _, r := range roles[0].Rules {
			for _, banned := range []string{"serviceaccounts/token", "escalate", "bind", "*"} {
				Expect(r.Resources).NotTo(ContainElement(banned))
				Expect(r.Verbs).NotTo(ContainElement(banned))
			}
		}
	})

	It("is bound to the plugin ServiceAccount", func() {
		rbac := readManifests(rbacFile)
		account := find(rbac, "ServiceAccount").Metadata.Name

		Expect(binding.Metadata.Name).To(Equal("plugin-telemetry"))
		Expect(binding.RoleRef.Kind).To(Equal("ClusterRole"))
		Expect(binding.RoleRef.Name).To(Equal(role.Metadata.Name))
		Expect(binding.Subjects).To(HaveLen(1))
		Expect(binding.Subjects[0].Kind).To(Equal("ServiceAccount"))
		Expect(binding.Subjects[0].Name).To(Equal(account))
	})
})
