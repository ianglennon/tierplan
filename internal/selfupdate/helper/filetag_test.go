// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The local tag that the compose file names is moved to the new image once the update is final, so that the next
// docker compose up does not start the old version on the new database (D-25).

// behind is the ID of the image that has the name ref, "" when no image has it.
func (s *scene) behind(ref string) string {
	s.t.Helper()
	detail, _, err := s.client.ImageDetail(testsupport.Context(s.t), ref)
	switch {
	case dockerx.IsNotFound(err):
		return ""
	case err != nil:
		s.t.Fatal(err)
	}
	return detail.ID
}

// tagWrites are the writes of the run that give an image a name.
func (s *scene) tagWrites() []string {
	return slices.DeleteFunc(s.writes(), func(w string) bool {
		path, _, _ := strings.Cut(w, "?")
		return !strings.HasSuffix(path, "/tag")
	})
}

// warnings are the warnings and errors of the runs, without the one every scene has: the fake shows no chosen MAC
// address on a new container.
func (s *scene) warnings() []string {
	return slices.DeleteFunc(strings.Split(s.logs.String(), "\n"), func(line string) bool {
		return !strings.Contains(line, "level=WARN") && !strings.Contains(line, "level=ERROR") || strings.Contains(line, "MAC address")
	})
}

// fileNames makes the server the container of a compose service whose file names ref, which is a name of the old image.
func fileNames(ref string) func(*dockertest.FakeConfig, *selfupdatewire.Plan) {
	return func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
		composed(cfg, plan)
		cfg.Containers[0].Inspect.Document.Config.Image, cfg.Containers[0].Image = ref, ref
		cfg.Images[0].RepoTags = []string{oldRef, ref}
	}
}

func TestMoveFileTag(t *testing.T) {
	t.Run("after the update", func(t *testing.T) {
		s := newScene(t, composed)
		var atTag []selfupdatewire.Outcome
		s.onWrite = func(write string) {
			if path, _, _ := strings.Cut(write, "?"); strings.HasSuffix(path, "/tag") {
				res, _ := s.result()
				atTag = append(atTag, res.Outcome)
			}
		}
		s.updated()
		if got := s.behind(fileRef); got != newImageID {
			t.Errorf("%s is of %s, want the new image\n%s", fileRef, got, s.logs)
		}
		if want := []selfupdatewire.Outcome{selfupdatewire.OutcomeUpdated}; !slices.Equal(atTag, want) {
			t.Errorf("the result when the tag is moved: %q, want %q", atTag, want)
		}
		verbs := s.verbs()
		if want := []string{"tag", "remove container", "remove helper"}; len(verbs) < 3 || !slices.Equal(verbs[len(verbs)-3:], want) {
			t.Errorf("writes %q, want them to end in %q", verbs, want)
		}
		if !strings.Contains(s.logs.String(), fileRef) {
			t.Errorf("the log does not name %s:\n%s", fileRef, s.logs)
		}
		// The other names of the two images stay.
		if s.behind(oldRef) != oldImageID || s.behind(newRef) != newImageID {
			t.Errorf("%s of %s, %s of %s", oldRef, s.behind(oldRef), newRef, s.behind(newRef))
		}
	})
	t.Run("not after a rollback", func(t *testing.T) {
		s := newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			composed(cfg, plan)
			onNew(cfg, func(d *container.InspectResponse) { d.HostConfig.Privileged = true })
		})
		s.withData()
		s.outcome(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonConfigDiffers)
		if got := s.behind(fileRef); got != oldImageID || len(s.tagWrites()) != 0 {
			t.Errorf("%s is of %s after %q", fileRef, got, s.tagWrites())
		}
		if label, there := s.inspect(oldID).Config.Labels[selfupdate.FileImageLabel]; there {
			t.Errorf("the old container has %s=%q", selfupdate.FileImageLabel, label)
		}
	})
}

func TestMoveFileTagLeavesAlone(t *testing.T) {
	const (
		other   = "registry.example/tierplan:other-build"
		otherID = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		mirror  = "mirror.example:5000/apps/tierplan:0.5"
	)
	for name, c := range map[string]struct {
		change func(*dockertest.FakeConfig, *selfupdatewire.Plan)
		// ref is the name that is looked at, and want the image behind it afterwards, "" for none.
		ref, want string
		moved     bool
	}{
		"another image behind the tag": {func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			composed(cfg, plan)
			cfg.Images[0].RepoTags = []string{oldRef}
			cfg.Images = append(cfg.Images, dockertest.FakeImage{ID: otherID, RepoTags: []string{fileRef, other}})
		}, fileRef, otherID, false},
		"no such tag": {func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			composed(cfg, plan)
			cfg.Images[0].RepoTags = []string{oldRef}
		}, fileRef, "", false},
		"a reference with a digest": {fileNames(fileRef + "@sha256:" + strings.Repeat("a", 64)), fileRef, "", false},
		"an exact version":          {fileNames(oldRef), oldRef, oldImageID, false},
		"edge":                      {fileNames("registry.example/tierplan:edge"), "registry.example/tierplan:edge", oldImageID, false},
		"latest":                    {fileNames("registry.example/tierplan:latest"), "registry.example/tierplan:latest", oldImageID, false},
		"no tag":                    {fileNames("registry.example/tierplan"), "registry.example/tierplan:latest", "", false},
		"a mirror's floating tag":   {fileNames(mirror), mirror, newImageID, true},
		"the minor version changed": {func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			composed(cfg, plan)
			plan.To.Version = "v0.6.0"
		}, fileRef, oldImageID, false},
		"docker run": {func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
			cfg.Containers[0].Inspect.Document.Config.Image, cfg.Containers[0].Image = fileRef, fileRef
			cfg.Images[0].RepoTags = []string{oldRef, fileRef}
		}, fileRef, oldImageID, false},
		// Whoever may set the container's labels chooses this text: it is read as a reference before it is used.
		"a label that is no reference": {func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
			composed(cfg, plan)
			cfg.Containers[0].Inspect.Document.Config.Labels[selfupdate.FileImageLabel] = "../containers/tierplan:0.5"
			cfg.Containers[0].Labels[selfupdate.FileImageLabel] = "../containers/tierplan:0.5"
		}, fileRef, oldImageID, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, c.change)
			s.updated()
			if got := s.behind(c.ref); got != c.want {
				t.Errorf("%s is of %q, want %q\n%s", c.ref, got, c.want, s.logs)
			}
			if got := s.tagWrites(); (len(got) == 1) != c.moved || len(got) > 1 {
				t.Errorf("tags given: %q", got)
			}
			if s.state(oldID) != "" || s.state(helperID) != "" {
				t.Errorf("the old container is %s, the helper %s", s.state(oldID), s.state(helperID))
			}
			if got := s.warnings(); len(got) != 0 {
				t.Errorf("warnings: %q", got)
			}
			for _, line := range s.fake.RequestLines() {
				if strings.Contains(line, "..") {
					t.Errorf("the label's text went into a request: %s", line)
				}
			}
		})
	}
	t.Run("a service", func(t *testing.T) {
		s := newServiceScene(t, nil)
		s.updated()
		if got := s.tagWrites(); len(got) != 0 {
			t.Errorf("tags given: %q", got)
		}
		if strings.Contains(string(s.spec()), selfupdate.FileImageLabel) {
			t.Errorf("the service has the label: %s", s.spec())
		}
	})
}

// A tag that cannot be moved is a warning: the update is as it is, and the old container and the helper go as without it.
func TestMoveFileTagFails(t *testing.T) {
	for name, status := range map[string]int{"refused": 403, "it fails": 500, "the image is gone": 404} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, func(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
				composed(cfg, plan)
				cfg.WriteFault = func(_, path string) dockertest.Fault {
					if strings.HasSuffix(path, "/tag") {
						return dockertest.FaultStatus(status)
					}
					return dockertest.FaultNone
				}
			})
			s.updated()
			if got := s.behind(fileRef); got != oldImageID || len(s.tagWrites()) == 0 {
				t.Errorf("%s is of %s after %q", fileRef, got, s.tagWrites())
			}
			if s.state(oldID) != "" || s.state(helperID) != "" {
				t.Errorf("the old container is %s, the helper %s", s.state(oldID), s.state(helperID))
			}
			if got := s.warnings(); len(got) != 1 || !strings.Contains(got[0], "level=WARN") || !strings.Contains(got[0], fileRef) {
				t.Errorf("want one warning that names %s: %q", fileRef, got)
			}
		})
	}
}

// A helper that is cut off after the result moves the tag when it is started again, and one that had moved it moves
// nothing a second time.
func TestMoveFileTagAfterACrash(t *testing.T) {
	var places []string
	clean := newScene(t, composed)
	o := clean.options()
	o.After = func(at string) error {
		places = append(places, at)
		return nil
	}
	if err := Run(testsupport.Context(t), o); err != nil {
		t.Fatal(err)
	}
	from := slices.Index(places, "result written")
	if from < 0 || clean.behind(fileRef) != newImageID {
		t.Fatalf("no update to cut off: %q, the tag is of %s", places, clean.behind(fileRef))
	}
	for i := from; i < len(places); i++ {
		t.Run(places[i], func(t *testing.T) {
			s := newScene(t, composed)
			o := s.options()
			seen := 0
			o.After = func(string) error {
				if seen++; seen == i+1 {
					return errDies
				}
				return nil
			}
			if err := Run(testsupport.Context(t), o); !errors.Is(err, errDies) {
				t.Fatalf("the run did not come to its place: %v", err)
			}
			if i == from && s.behind(fileRef) != oldImageID {
				t.Errorf("the tag is moved as the result is written")
			}
			if s.state(helperID) != "" {
				if err := s.run(testsupport.Context(t)); err != nil {
					t.Fatalf("%v\n%s", err, s.logs)
				}
			}
			if res, _ := s.result(); res.Outcome != selfupdatewire.OutcomeUpdated {
				t.Errorf("result %+v", res)
			}
			if got := s.behind(fileRef); got != newImageID {
				t.Errorf("%s is of %s\n%s", fileRef, got, s.logs)
			}
			if got := s.tagWrites(); len(got) != 1 {
				t.Errorf("tags given: %q", got)
			}
			if s.state(oldID) != "" || s.state(helperID) != "" {
				t.Errorf("the old container is %s, the helper %s", s.state(oldID), s.state(helperID))
			}
		})
	}
}
