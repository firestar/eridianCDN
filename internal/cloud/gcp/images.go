package gcp

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// Catalog v2 images (card CS4): the latest image of every non-deprecated
// family in the public image projects below (every architecture), the
// project's own images, and typed references resolved with images.get or
// images.getFromFamily. Each image carries its package format.

// publicImageProject is a Google-maintained image project.
type publicImageProject struct {
	project, publisher, format string
	// keep, when set, limits the families offered.
	keep func(family string) bool
}

var windowsServerRe = regexp.MustCompile(`^windows-[0-9]{4}(-core)?$`)

// publicImageProjects are the OS image projects offered: Ubuntu LTS and
// Ubuntu Pro LTS, Debian, RHEL, Rocky Linux, AlmaLinux, SLES, openSUSE and
// Windows Server (2016, 2019, 2022, 2025, Core included).
var publicImageProjects = []publicImageProject{
	{"ubuntu-os-cloud", "Canonical", "deb", func(f string) bool { return strings.Contains(f, "-lts") }},
	{"ubuntu-os-pro-cloud", "Canonical", "deb", func(f string) bool { return strings.Contains(f, "-lts") }},
	{"debian-cloud", "Debian", "deb", nil},
	{"rhel-cloud", "Red Hat", "rpm", nil},
	{"rocky-linux-cloud", "CIQ", "rpm", nil},
	{"almalinux-cloud", "AlmaLinux OS Foundation", "rpm", nil},
	{"suse-cloud", "SUSE", "rpm", nil},
	{"opensuse-cloud", "openSUSE Project", "rpm", nil},
	{"windows-cloud", "Microsoft", "msi", windowsServerRe.MatchString},
}

// PublicImageProjects lists the public image projects catalog v2 offers.
func PublicImageProjects() []string {
	out := make([]string, len(publicImageProjects))
	for i, p := range publicImageProjects {
		out[i] = p.project
	}
	return out
}

func publicInfo(project string) (publicImageProject, bool) {
	for _, p := range publicImageProjects {
		if p.project == project {
			return p, true
		}
	}
	return publicImageProject{}, false
}

func publicProject(project string) bool {
	_, ok := publicInfo(project)
	return ok
}

// curatedRules map a GCE family or image name to an apiv1 curated family.
var curatedRules = []struct {
	re *regexp.Regexp
	id func(m []string) string
}{
	{regexp.MustCompile(`^ubuntu-(?:[a-z]+-)*?([0-9]{2})([0-9]{2})(?:-|$)`), func(m []string) string { return "ubuntu-" + m[1] + "." + m[2] }},
	{regexp.MustCompile(`^debian-([0-9]+)(?:-|$)`), func(m []string) string { return "debian-" + m[1] }},
	{regexp.MustCompile(`^rhel-([0-9]+)(?:-|$)`), func(m []string) string { return "rhel-" + m[1] }},
	{regexp.MustCompile(`^rocky-linux-([0-9]+)(?:-|$)`), func(m []string) string { return "rocky-" + m[1] }},
	{regexp.MustCompile(`^almalinux-([0-9]+)(?:-|$)`), func(m []string) string { return "almalinux-" + m[1] }},
	{regexp.MustCompile(`^sles-([0-9]+)(?:-|$)`), func(m []string) string { return "sles-" + m[1] }},
	{regexp.MustCompile(`^opensuse-leap-([0-9]+)(?:-|$)`), func(m []string) string { return "opensuse-leap-" + m[1] }},
	{regexp.MustCompile(`^windows-(?:server-)?([0-9]{4})(-core)?(?:-|$)`), func(m []string) string { return "windows-" + m[1] + m[2] }},
}

// curatedFamily is the apiv1.CloudImageFamilies ID of the image (from its
// family, else its name), "" when it is not a curated family.
func (im gceImage) curatedFamily() string {
	for _, s := range []string{im.Family, im.Name} {
		for _, r := range curatedRules {
			if m := r.re.FindStringSubmatch(s); m != nil {
				if id := r.id(m); validFamily(id) {
					return id
				}
			}
		}
	}
	return ""
}

func validFamily(id string) bool {
	_, ok := apiv1.ImageFamily(id)
	return ok
}

var (
	debWords = []string{"ubuntu", "debian"}
	rpmWords = []string{"rhel", "centos", "rocky", "alma", "sles", "suse", "fedora", "oracle", "amazon"}
)

// packageFormat is the package format the image's OS installs: msi for
// Windows, else from the public project, the projects of its licenses
// (images built from a public image keep its license), or its family and
// name. "" when unknown (any package of the OS fits).
func (im gceImage) packageFormat() string {
	if im.os() == "windows" {
		return "msi"
	}
	if p, ok := publicInfo(im.project); ok {
		return p.format
	}
	for _, l := range im.Licenses {
		if i := strings.Index(l, "/projects/"); i >= 0 {
			proj, _, _ := strings.Cut(l[i+len("/projects/"):], "/")
			if p, ok := publicInfo(proj); ok {
				return p.format
			}
		}
	}
	s := strings.ToLower(im.Family + " " + im.Name)
	for _, w := range debWords {
		if strings.Contains(s, w) {
			return "deb"
		}
	}
	for _, w := range rpmWords {
		if strings.Contains(s, w) {
			return "rpm"
		}
	}
	return ""
}

func (im gceImage) publisher() string {
	if p, ok := publicInfo(im.project); ok {
		return p.publisher
	}
	return ""
}

// version is the image's creation date.
func (im gceImage) version() string {
	if len(im.CreationTimestamp) >= 10 {
		return im.CreationTimestamp[:10]
	}
	return ""
}

func (im gceImage) created() time.Time {
	t, _ := time.Parse(time.RFC3339, im.CreationTimestamp)
	return t
}

// v2Option is the catalog v2 entry: curated family name when known, the
// architecture, and the GCE family (public images listed by family) or the
// image name.
func (im gceImage) v2Option(byFamily bool) apiv1.CloudOption {
	o := im.option()
	label := ""
	if f, ok := apiv1.ImageFamily(o.Family); ok {
		label = f.Name
	}
	if label == "" {
		label = cmp.Or(trim(im.Description), im.Family, im.Name)
	}
	tag := im.Name
	if byFamily && im.Family != "" {
		tag = im.Family
	}
	o.Name = fmt.Sprintf("%s · %s (%s)", label, im.arch(), tag)
	if im.deprecation() != "" {
		o.Name += " · " + strings.ToLower(im.deprecation())
	}
	return o
}

// imageFields limits images.list answers to what the catalog reads.
const imageFields = "items(name,description,status,architecture,family,creationTimestamp,diskSizeGb,licenses,labels,guestOsFeatures,deprecated),nextPageToken"

// listImages lists a project's images (paginated).
func (p *Provider) listImages(ctx context.Context, a *account, project string) ([]gceImage, error) {
	var out []gceImage
	next := ""
	for range maxPages {
		q := url.Values{"maxResults": {"500"}, "fields": {imageFields}}
		if next != "" {
			q.Set("pageToken", next)
		}
		var page struct {
			Items         []gceImage `json:"items"`
			NextPageToken string     `json:"nextPageToken"`
		}
		if err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+project+"/global/images", q, nil, &page); err != nil {
			return nil, err
		}
		for _, im := range page.Items {
			im.project = project
			out = append(out, im)
		}
		if next = page.NextPageToken; next == "" {
			break
		}
	}
	return out, nil
}

// latestPerFamily keeps the newest current image of each family.
func latestPerFamily(list []gceImage, keep func(string) bool) []gceImage {
	best := map[string]gceImage{}
	for _, im := range list {
		if im.Family == "" || !im.current() || !nameRe.MatchString(im.Name) || (keep != nil && !keep(im.Family)) {
			continue
		}
		if cur, ok := best[im.Family]; !ok || im.created().After(cur.created()) ||
			(im.created().Equal(cur.created()) && im.Name > cur.Name) {
			best[im.Family] = im
		}
	}
	out := make([]gceImage, 0, len(best))
	for _, f := range sortedKeys(best) {
		out = append(out, best[f])
	}
	return out
}

// maxOwnImages bounds the project's own images offered (newest first).
const maxOwnImages = 500

// cachedImages holds the public images for CatalogTTL: they are global,
// so every zone's catalog shares one listing.
type cachedImages struct {
	list    []gceImage
	expires time.Time
}

// publicImages returns the latest image of every family of the public
// image projects. A project the account cannot read is skipped (logged).
func (p *Provider) publicImages(ctx context.Context, a *account) ([]gceImage, error) {
	p.mu.Lock()
	if e, ok := p.images[a.ck]; ok && p.opts.Now().Before(e.expires) {
		p.mu.Unlock()
		return e.list, nil
	}
	p.mu.Unlock()
	var out []gceImage
	for _, pp := range publicImageProjects {
		list, err := p.listImages(ctx, a, pp.project)
		if s := statusOf(err); s == 403 || s == 404 {
			p.log.Warn("gcp: public image project not readable; skipped", "project", pp.project, "err", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, latestPerFamily(list, pp.keep)...)
	}
	p.mu.Lock()
	p.images[a.ck] = cachedImages{list: out, expires: p.opts.Now().Add(p.opts.CatalogTTL)}
	p.mu.Unlock()
	return out, nil
}

// ownImages returns the project's own current images, newest first.
func (p *Provider) ownImages(ctx context.Context, a *account) ([]gceImage, error) {
	list, err := p.listImages(ctx, a, a.project)
	if err != nil {
		return nil, err
	}
	var out []gceImage
	for _, im := range list {
		if im.current() && nameRe.MatchString(im.Name) {
			out = append(out, im)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].created().After(out[j].created()) })
	return out[:min(len(out), maxOwnImages)], nil
}
