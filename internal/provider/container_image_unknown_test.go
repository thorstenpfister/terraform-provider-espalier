package provider

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/thorstenpfister/terraform-provider-espalier/internal/client"
)

// fakeContainerClient keeps one container of an image with an entrypoint and
// a PATH. While imageGone, it reports the container like the CLI does
// without its image: the image's environment and entrypoint not told apart.
type fakeContainerClient struct {
	client.Client
	mu        sync.Mutex
	container *client.Container
	imageGone bool
	created   int
}

func (f *fakeContainerClient) Version(context.Context) (string, error) { return testedCLIVersion, nil }

func (f *fakeContainerClient) ImageName(_ context.Context, ref string) (string, error) {
	return client.NormalizeReference(ref, "docker.io"), nil
}

func (f *fakeContainerClient) CreateContainer(_ context.Context, spec client.ContainerSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	spec.Image = client.NormalizeReference(spec.Image, "docker.io")
	spec.Entrypoint = []string{"/app"}
	spec.Workdir, spec.CPUs, spec.Platform, spec.User, spec.Runtime = "/", 4, "linux/arm64", "0:0", "container-runtime-linux"
	f.container = &client.Container{ContainerSpec: spec, MemoryBytes: 1 << 30, State: "stopped"}
	f.created++
	f.imageGone = false // creating pulls the image
	return nil
}

func (f *fakeContainerClient) StartContainer(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.container.State = "running"
	return nil
}

func (f *fakeContainerClient) Container(context.Context, string) (*client.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.container == nil {
		return nil, nil
	}
	c := *f.container
	c.Env = maps.Clone(c.Env)
	if f.imageGone {
		c.ImageUnknown = true
		if c.Env == nil {
			c.Env = map[string]string{}
		}
		c.Env["PATH"] = "/bin"
		c.Command = append(append([]string(nil), c.Entrypoint...), c.Command...)
		c.Entrypoint = nil
	}
	return &c, nil
}

func (f *fakeContainerClient) DeleteContainer(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.container = nil
	return nil
}

// A container whose image was deleted or is unreadable stays as it is,
// unless its environment really changed.
func TestContainerImageUnknown(t *testing.T) {
	addr := "espalier_container.test"
	empty := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	for name, env := range map[string]string{"none": "", "empty": "env = {}", "some": `env = { FOO = "bar" }`} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeContainerClient{}
			set := func(fn func()) func() {
				return func() {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					fn()
				}
			}
			config := fmt.Sprintf(`
resource "espalier_container" "test" {
  name    = "fake"
  image   = "app:1"
  command = ["serve"]
  %s
}`, env)
			steps := []resource.TestStep{
				{Config: config},
				{PreConfig: set(func() { fake.imageGone = true }), Config: config, ConfigPlanChecks: empty},
				{PreConfig: set(func() { fake.imageGone = false }), Config: config, ConfigPlanChecks: empty},
			}
			wantCreated := 1
			if name == "some" {
				wantCreated = 2
				steps = append(steps, resource.TestStep{
					PreConfig: set(func() { fake.imageGone, fake.container.Env = true, map[string]string{"FOO": "changed"} }),
					Config:    config,
					ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(addr, plancheck.ResourceActionDestroyBeforeCreate),
					}},
					ConfigStateChecks: []statecheck.StateCheck{statecheck.ExpectKnownValue(addr, tfjsonpath.New("env"),
						knownvalue.MapExact(map[string]knownvalue.Check{"FOO": knownvalue.StringExact("bar")}))},
				})
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
					"espalier": providerserver.NewProtocol6WithError(&espalierProvider{version: "test", client: fake}),
				},
				Steps: steps,
			})
			if fake.created != wantCreated {
				t.Errorf("created %d containers, want %d", fake.created, wantCreated)
			}
		})
	}
}

const unknownImageTag = "espalier-test/unknown:1"

// The same against the runtime: the container's image is a tag of its own,
// which is deleted.
func TestAccContainerImageDeleted(t *testing.T) {
	requireImagesAbsent(t, unknownImageTag)
	ctx := context.Background()
	if err := testClient.PullImage(ctx, client.ImageSpec{Reference: "busybox:1.37", Platform: "linux/arm64"}); err != nil {
		t.Fatal(err)
	}
	if err := testClient.TagImage(ctx, "busybox:1.37", unknownImageTag); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := deleteImages([]string{unknownImageTag}); err != nil {
			t.Error(err)
		}
	})
	config := fmt.Sprintf(`
resource "espalier_container" "test" {
  name    = "espalier-test-unknown"
  image   = %q
  command = ["sleep", "3600"]
  env     = { FOO = "bar" }
}`, unknownImageTag)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProviders,
		CheckDestroy:             checkContainersGone("espalier-test-unknown"),
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					if err := testClient.DeleteImage(ctx, "docker.io/"+unknownImageTag); err != nil {
						t.Fatal(err)
					}
				},
				Config:           config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			},
		},
	})
}
