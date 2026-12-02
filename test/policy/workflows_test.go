package policy_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v4"
)

const (
	workflowDir     = "../../.github/workflows"
	repoRoot        = "../.."
	releaseConfig   = "release-please-config.json"
	releaseManifest = ".release-please-manifest.json"
	releaseWorkflow = "release.yml"
)

var (
	pinnedAction  = regexp.MustCompile(`^[\w.-]+/[\w./-]+@[0-9a-f]{40}$`)
	pinnedDocker  = regexp.MustCompile(`^docker://.+@sha256:[0-9a-f]{64}$`)
	pinnedImage   = regexp.MustCompile(`^[\w./-]+:[\w.-]+@sha256:[0-9a-f]{64}$`)
	usesLine      = regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*(\S+)(.*)$`)
	versionNote   = regexp.MustCompile(`^\s+# v\d+\.\d+\.\d+$`)
	secretsUse    = regexp.MustCompile(`\$\{\{[^}]*\bsecrets\b|secrets:\s*inherit`)
	privileged    = regexp.MustCompile(`pull_request_target|workflow_run`)
	pushPattern   = regexp.MustCompile(`docker\s+push|--push\b|push:\s*true|push=true|type=registry|packages:\s*write`)
	readOnlyScope = map[string]bool{"read": true, "none": true}
	semver        = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

	releaseWriteScopes = map[string]bool{"contents": true, "issues": true, "pull-requests": true, "packages": true}
)

type workflow struct {
	On          any            `yaml:"on"`
	Permissions any            `yaml:"permissions"`
	Jobs        map[string]job `yaml:"jobs"`
}

type job struct {
	If             string `yaml:"if"`
	Needs          any    `yaml:"needs"`
	Permissions    any    `yaml:"permissions"`
	TimeoutMinutes int    `yaml:"timeout-minutes"`
	Uses           string `yaml:"uses"`
	Steps          []step `yaml:"steps"`
}

type step struct {
	ID   string         `yaml:"id"`
	Uses string         `yaml:"uses"`
	Run  string         `yaml:"run"`
	With map[string]any `yaml:"with"`
}

type workflowFile struct {
	name string
	raw  string
	doc  workflow
}

func loadWorkflows() ([]workflowFile, error) {
	fsys := os.DirFS(workflowDir)
	var names []string
	for _, pattern := range []string{"*.yml", "*.yaml"} {
		matches, err := fs.Glob(fsys, pattern)
		if err != nil {
			return nil, fmt.Errorf("glob %s: %w", pattern, err)
		}
		names = append(names, matches...)
	}
	sort.Strings(names)

	files := make([]workflowFile, 0, len(names))
	for _, name := range names {
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		var doc workflow
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		files = append(files, workflowFile{name: name, raw: string(raw), doc: doc})
	}

	return files, nil
}

func isPinned(uses string) bool {
	return strings.HasPrefix(uses, "./") || pinnedAction.MatchString(uses) || pinnedDocker.MatchString(uses)
}

func isEmptyMapping(v any) bool {
	m, ok := v.(map[string]any)

	return ok && len(m) == 0
}

func disallowedScopes(v any, writable map[string]bool) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return []string{fmt.Sprintf("not a mapping: %v", v)}
	}
	var bad []string
	for scope, level := range m {
		s, _ := level.(string)
		if !readOnlyScope[s] && (s != "write" || !writable[scope]) {
			bad = append(bad, fmt.Sprintf("%s: %v", scope, level))
		}
	}
	sort.Strings(bad)

	return bad
}

func writableScopes(name string) map[string]bool {
	if name == releaseWorkflow {
		return releaseWriteScopes
	}

	return nil
}

func findWorkflow(name string) (workflowFile, bool) {
	for _, wf := range workflows {
		if wf.name == name {
			return wf, true
		}
	}

	return workflowFile{}, false
}

func readJSON(name string, v any) {
	GinkgoHelper()

	Expect(json.Unmarshal(readRepoFile(name), v)).To(Succeed(), "parse %s", name)
}

func sortedJobs(wf workflow) []string {
	names := make([]string, 0, len(wf.Jobs))
	for name := range wf.Jobs {
		names = append(names, name)
	}
	sort.Strings(names)

	return names
}

var workflows, loadErr = loadWorkflows()

var _ = Describe("CI workflows", func() {
	It("load without errors", func() {
		Expect(loadErr).NotTo(HaveOccurred())
	})

	It("include ci.yml and release.yml", func() {
		var names []string
		for _, wf := range workflows {
			names = append(names, wf.name)
		}
		Expect(names).To(ContainElements("ci.yml", releaseWorkflow))
	})

	for _, wf := range workflows {
		Describe(wf.name, func() {
			It("pins every action to a commit SHA", func() {
				var unpinned []string
				for _, name := range sortedJobs(wf.doc) {
					j := wf.doc.Jobs[name]
					if j.Uses != "" && !isPinned(j.Uses) {
						unpinned = append(unpinned, name+": "+j.Uses)
					}
					for _, s := range j.Steps {
						if s.Uses != "" && !isPinned(s.Uses) {
							unpinned = append(unpinned, name+": "+s.Uses)
						}
					}
				}
				Expect(unpinned).To(BeEmpty())
			})

			It("names the release of every SHA-pinned action in a comment", func() {
				var bare []string
				for _, m := range usesLine.FindAllStringSubmatch(wf.raw, -1) {
					if pinnedAction.MatchString(m[1]) && !versionNote.MatchString(m[2]) {
						bare = append(bare, m[0])
					}
				}
				Expect(bare).To(BeEmpty())
			})

			It("declares empty top-level permissions", func() {
				Expect(isEmptyMapping(wf.doc.Permissions)).To(BeTrue())
			})

			It("grants write permissions only where allowed", func() {
				bad := map[string][]string{}
				for _, name := range sortedJobs(wf.doc) {
					if scopes := disallowedScopes(wf.doc.Jobs[name].Permissions, writableScopes(wf.name)); len(scopes) > 0 {
						bad[name] = scopes
					}
				}
				Expect(bad).To(BeEmpty())
			})

			It("sets a timeout on every job", func() {
				var missing []string
				for _, name := range sortedJobs(wf.doc) {
					if wf.doc.Jobs[name].TimeoutMinutes <= 0 {
						missing = append(missing, name)
					}
				}
				Expect(missing).To(BeEmpty())
			})

			It("uses no secrets", func() {
				Expect(secretsUse.FindAllString(wf.raw, -1)).To(BeEmpty())
			})

			It("uses no privileged triggers", func() {
				Expect(privileged.FindAllString(wf.raw, -1)).To(BeEmpty())
			})

			It("does not persist checkout credentials", func() {
				var persisting []string
				for _, name := range sortedJobs(wf.doc) {
					for _, s := range wf.doc.Jobs[name].Steps {
						if strings.HasPrefix(s.Uses, "actions/checkout@") && s.With["persist-credentials"] != false {
							persisting = append(persisting, name)
						}
					}
				}
				Expect(persisting).To(BeEmpty())
			})

			It("keeps expressions out of run scripts", func() {
				var injected []string
				for _, name := range sortedJobs(wf.doc) {
					for _, s := range wf.doc.Jobs[name].Steps {
						if strings.Contains(s.Run, "${{") {
							injected = append(injected, name+": "+s.Run)
						}
					}
				}
				Expect(injected).To(BeEmpty())
			})

			if wf.name != releaseWorkflow {
				It("pushes nothing", func() {
					Expect(pushPattern.FindAllString(wf.raw, -1)).To(BeEmpty())
				})
			}
		})
	}
})

var _ = Describe("the release workflow", func() {
	It("grants release-please the permissions it documents", func() {
		wf, ok := findWorkflow(releaseWorkflow)
		Expect(ok).To(BeTrue())
		Expect(wf.doc.Jobs).To(HaveKey("release-please"))
		Expect(wf.doc.Jobs["release-please"].Permissions).To(Equal(map[string]any{
			"contents":      "write",
			"issues":        "write",
			"pull-requests": "write",
		}))
	})

	It("runs only on pushes to main", func() {
		wf, ok := findWorkflow(releaseWorkflow)
		Expect(ok).To(BeTrue())
		Expect(wf.doc.On).To(Equal(map[string]any{"push": map[string]any{"branches": []any{"main"}}}))
	})

	It("publishes only after release-please creates a release", func() {
		wf, ok := findWorkflow(releaseWorkflow)
		Expect(ok).To(BeTrue())
		var publishers []string
		for _, name := range sortedJobs(wf.doc) {
			j := wf.doc.Jobs[name]
			perms, _ := j.Permissions.(map[string]any)
			if perms["packages"] != "write" {
				continue
			}
			publishers = append(publishers, name)
			Expect(j.If).To(ContainSubstring("needs.release-please.outputs.release_created == 'true'"), name)
			Expect(j.Needs).To(Equal("release-please"), name)
		}
		Expect(publishers).NotTo(BeEmpty())
	})

	It("runs the published arm64 image's version command under QEMU", func() {
		wf, ok := findWorkflow(releaseWorkflow)
		Expect(ok).To(BeTrue())
		Expect(wf.doc.Jobs).To(HaveKey("publish"))
		steps := wf.doc.Jobs["publish"].Steps
		qemu, build, run := -1, -1, -1
		for i, s := range steps {
			switch {
			case strings.HasPrefix(s.Uses, "docker/setup-qemu-action@"):
				qemu = i
				Expect(s.With).To(HaveKeyWithValue("platforms", "arm64"))
				Expect(s.With).To(HaveKeyWithValue("image", MatchRegexp(pinnedImage.String())))
				Expect(s.With).To(HaveKeyWithValue("cache-image", false))
			case s.ID == "build":
				build = i
			case strings.Contains(s.Run, "docker run --rm --platform linux/arm64"):
				run = i
				Expect(s.Run).To(ContainSubstring(`"${IMAGE}" version`))
				Expect(s.Run).To(ContainSubstring("linux/arm64\""))
			}
		}
		Expect(qemu).To(BeNumerically(">=", 0), "no setup-qemu-action step")
		Expect(run).To(BeNumerically(">", build), "no arm64 run after the build")
		Expect(build).To(BeNumerically(">", qemu))
	})

	It("versions a Go module from 0.1.0 and keeps breaking changes on 0.x", func() {
		var cfg struct {
			Packages map[string]struct {
				ReleaseType       string `json:"release-type"`
				InitialVersion    string `json:"initial-version"`
				BumpMinorPreMajor bool   `json:"bump-minor-pre-major"`
			} `json:"packages"`
		}
		readJSON(releaseConfig, &cfg)
		Expect(cfg.Packages).To(HaveKey("."))
		Expect(cfg.Packages["."].ReleaseType).To(Equal("go"))
		Expect(cfg.Packages["."].InitialVersion).To(Equal("0.1.0"))
		Expect(cfg.Packages["."].BumpMinorPreMajor).To(BeTrue())
	})

	It("keeps the manifest empty until the first release, then semver", func() {
		var manifest map[string]string
		readJSON(releaseManifest, &manifest)
		if len(manifest) > 0 {
			Expect(manifest).To(HaveKeyWithValue(".", MatchRegexp(semver.String())))
			Expect(manifest["."]).NotTo(Equal("0.0.0"))
		}
	})
})

var _ = DescribeTable("the push pattern",
	func(text string, want bool) {
		Expect(pushPattern.MatchString(text)).To(Equal(want))
	},
	Entry("matches docker push", "docker push img", true),
	Entry("matches buildx --push", "docker buildx build --push .", true),
	Entry("matches push: true", "push: true", true),
	Entry("matches an output with push=true", "--output type=image,name=img,push=true", true),
	Entry("matches a registry output", "--output type=registry", true),
	Entry("ignores the push trigger", "on:\n  push:\n    branches: [main]", false),
)

var _ = DescribeTable("the secrets pattern",
	func(text string, want bool) {
		Expect(secretsUse.MatchString(text)).To(Equal(want))
	},
	Entry("matches property access", "${{ secrets.TOKEN }}", true),
	Entry("matches index access", "${{ secrets['TOKEN'] }}", true),
	Entry("matches the whole context", "${{ toJSON(secrets) }}", true),
	Entry("matches inherited secrets", "secrets: inherit", true),
	Entry("ignores other expressions", "${{ github.ref }}", false),
)

const e2eWorkflow = "e2e.yml"

var (
	e2eSuites     = regexp.MustCompile(`(?m)^E2E_SUITES\s*:?=\s*(.*)$`)
	e2eMatrixCNPG = regexp.MustCompile(`(?m)^E2E_MATRIX_CNPG\s*\??=\s*(.*)$`)
	cnpgVersion   = regexp.MustCompile(`(?m)^CNPG_VERSION\s*\??=\s*(.*)$`)
	// cnpgMatrix is the JSON array after the last || of the matrix expression.
	cnpgMatrix = regexp.MustCompile(`'(\[[^']*\])'\)\s*\}\}$`)
)

var _ = It("offers every Makefile e2e suite and measure in e2e.yml", func() {
	match := e2eSuites.FindStringSubmatch(string(readRepoFile("Makefile")))
	Expect(match).NotTo(BeNil())

	wf, ok := findWorkflow(e2eWorkflow)
	Expect(ok).To(BeTrue())
	var doc struct {
		On struct {
			Dispatch struct {
				Inputs map[string]struct {
					Options []string `yaml:"options"`
				} `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
	}
	Expect(yaml.Unmarshal([]byte(wf.raw), &doc)).To(Succeed())

	Expect(doc.On.Dispatch.Inputs).To(HaveKey("suite"))
	Expect(doc.On.Dispatch.Inputs["suite"].Options).To(ConsistOf(append(strings.Fields(match[1]), "measure")))
})

var _ = Describe("the Makefile", func() {
	It("pushes no image", func() {
		Expect(pushPattern.FindAllString(string(readRepoFile("Makefile")), -1)).To(BeEmpty())
	})
})

var _ = It("runs e2e.yml on the Makefile's E2E_MATRIX_CNPG", func() {
	makefile := string(readRepoFile("Makefile"))
	matrix := e2eMatrixCNPG.FindStringSubmatch(makefile)
	Expect(matrix).NotTo(BeNil())
	version := cnpgVersion.FindStringSubmatch(makefile)
	Expect(version).NotTo(BeNil())

	wf, ok := findWorkflow(e2eWorkflow)
	Expect(ok).To(BeTrue())
	var doc struct {
		Jobs struct {
			E2E struct {
				Strategy struct {
					Matrix struct {
						CNPG string `yaml:"cnpg"`
					} `yaml:"matrix"`
				} `yaml:"strategy"`
			} `yaml:"e2e"`
		} `yaml:"jobs"`
	}
	Expect(yaml.Unmarshal([]byte(wf.raw), &doc)).To(Succeed())
	array := cnpgMatrix.FindStringSubmatch(doc.Jobs.E2E.Strategy.Matrix.CNPG)
	Expect(array).NotTo(BeNil(), doc.Jobs.E2E.Strategy.Matrix.CNPG)

	var cnpg []string
	Expect(json.Unmarshal([]byte(array[1]), &cnpg)).To(Succeed())
	Expect(cnpg).To(Equal(strings.Fields(matrix[1])))
	Expect(cnpg).To(ContainElement(strings.TrimSpace(version[1])))
})
