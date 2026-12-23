package unit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// releasesGH keeps the releases of a project in a file. It fails once at the
// step that the file "broken" names, and never changes a public release. The
// file "asset" changes the answer for each file of a draft, only once if the
// file "late" exists.
const releasesGH = `#!/bin/sh
set -eu
state="$RECORDED/releases.json"
step() {
  printf '%s\n' "$1" >> "$RECORDED/calls.log"
  if [ "$(cat "$RECORDED/broken" 2>/dev/null)" = "$1" ]; then
    rm "$RECORDED/broken"
    echo 'gh: Server Error (HTTP 502)' >&2
    exit 1
  fi
}
change() {
  jq --arg tag "$tag" "$@" "$state" > "$state.new"
  mv "$state.new" "$state"
}
command="$1 $2"
tag=${3:-}
case "$command" in
  'api --paginate')
    step list
    answer=.
    if [ -e "$RECORDED/asset" ] && jq -e 'any(.[]; .draft)' "$state" > /dev/null; then
      answer=$(cat "$RECORDED/asset")
      [ ! -e "$RECORDED/late" ] || rm "$RECORDED/asset"
    fi
    jq -c "[[], map(.assets |= (. // [] | map($answer)))]" "$state"
    ;;
  'release create' | 'release upload')
    shift 3
    case " $* " in *' --clobber '*) clobber=true ;; *) clobber=false ;; esac
    if [ "$command" = 'release create' ]; then
      step create
      case " $* " in *' --draft --verify-tag '*) ;; *) echo 'not a draft of an existing tag' >&2; exit 1 ;; esac
      change '. + [{tag_name: $tag, draft: true, prerelease: false, assets: []}]'
    fi
    if [ "$(jq --arg tag "$tag" 'any(.[]; .tag_name == $tag and (.draft | not))' "$state")" = true ]; then
      echo 'the release is public' >&2
      exit 1
    fi
    while [ "$1" != --repo ]; do
      step "upload ${1##*/}"
      if [ "$clobber" = false ] && jq -e --arg tag "$tag" --arg name "${1##*/}" \
        'any(.[]; .tag_name == $tag and any(.assets[]; .name == $name))' "$state" > /dev/null; then
        echo 'the release already has the file' >&2
        exit 1
      fi
      digest=sha256:$( (sha256sum < "$1" 2>/dev/null || shasum -a 256 < "$1") | cut -d' ' -f1)
      change --arg name "${1##*/}" --arg digest "$digest" '
        map(if .tag_name == $tag then .assets |= map(select(.name != $name)) + [{name: $name, digest: $digest, state: "uploaded"}] else . end)'
      shift
    done
    ;;
  'release edit')
    step edit
    case " $* " in *" --tag $tag --verify-tag "*' --draft=false '*) ;; *) echo 'does not publish the tag' >&2; exit 1 ;; esac
    case " $* " in *' --latest=true '*) latest=true ;; *' --latest=false '*) latest=false ;; *) exit 1 ;; esac
    case " $* " in *' --prerelease=true '*) prerelease=true ;; *' --prerelease=false '*) prerelease=false ;; *) exit 1 ;; esac
    change --argjson latest "$latest" --argjson prerelease "$prerelease" '
      map(if .tag_name == $tag then .draft = false | .latest = $latest | .prerelease = $prerelease else . end)'
    ;;
  *) echo "unexpected command: $command" >&2; exit 1 ;;
esac
`

// registryDocker keeps each tag of an image in a file that holds its digest. It
// loses new tags if the file "lost" exists.
const registryDocker = `#!/bin/sh
set -eu
[ "$1 $2" = 'buildx imagetools' ]
verb=$3
if [ "$verb" = inspect ]; then reference=$6; else reference=$5; fi
name=${reference##*:}
if [ "$(cat "$RECORDED/broken" 2>/dev/null)" = "$verb $name" ]; then
  rm "$RECORDED/broken"
  echo "ERROR: unexpected status from HEAD request to $reference: 503 Service Unavailable" >&2
  exit 1
fi
case "$verb" in
  inspect)
    if [ ! -e "$RECORDED/image-$name" ]; then
      echo "ERROR: $reference: not found" >&2
      exit 1
    fi
    cat "$RECORDED/image-$name"
    ;;
  create)
    printf 'tag %s\n' "$name" >> "$RECORDED/calls.log"
    [ -e "$RECORDED/lost" ] || printf %s "${6##*@}" > "$RECORDED/image-$name"
    ;;
  *) exit 1 ;;
esac
`

const registryImage = "registry.example/owner/project"

type fakeRelease struct {
	Tag    string `json:"tag_name"`
	Draft  bool   `json:"draft"`
	Pre    bool   `json:"prerelease"`
	Latest bool   `json:"latest"`
	Assets []struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
	} `json:"assets"`
}

type releaseRun struct {
	*releaseAnswers
	tag string
}

func newReleaseRun(t *testing.T, tag string, releases ...map[string]any) *releaseRun {
	t.Helper()
	r := &releaseRun{newReleaseAnswers(t), tag}
	r.write("gh", []byte(releasesGH), 0o700)
	r.write("docker", []byte(registryDocker), 0o700)
	r.write("CHANGELOG.md", []byte("## [Unreleased]\n\n## ["+strings.TrimPrefix(tag, "v")+"] - 2026-11-04\n\n- Change.\n"), 0o600)
	if releases == nil {
		releases = []map[string]any{}
	}
	data, err := json.Marshal(releases)
	require.NoError(t, err)
	r.write("releases.json", data, 0o600)
	require.NoError(t, r.root.Mkdir("dist", 0o700))
	r.build("first")
	return r
}

func publicRelease(tag string) map[string]any {
	return map[string]any{"tag_name": tag, "draft": false, "prerelease": strings.Contains(tag, "-"), "assets": []any{}}
}

// build writes the files of a release. Only the signature differs between builds.
func (r *releaseRun) build(signature string) {
	r.t.Helper()
	r.write("dist/server.tar.gz", []byte("server"), 0o600)
	r.write("dist/client.zip", []byte("client"), 0o600)
	r.write("dist/project.intoto.jsonl", []byte(signature), 0o600)
}

func (r *releaseRun) command(name string, arguments ...string) (string, error) {
	r.t.Helper()
	script, err := filepath.Abs("../../.github/scripts/" + name)
	require.NoError(r.t, err)
	cmd := exec.CommandContext(r.t.Context(), "bash", "-c", `IFS='|'; exec "$SCRIPT" $ARGUMENTS`)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "PATH="+r.dir+string(os.PathListSeparator)+os.Getenv("PATH"), "RECORDED="+r.dir,
		"SCRIPT="+script, "ARGUMENTS="+strings.Join(arguments, "|"), "RELEASE_POLL_SECONDS=0")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return stderr.String(), err
	}
	return string(out), nil
}

func (r *releaseRun) publish() (string, error) {
	r.t.Helper()
	return r.command("publish-release.sh", "owner/project", r.tag, "dist")
}

func (r *releaseRun) addTags(digest string) (string, error) {
	r.t.Helper()
	return r.command("image-tags.sh", "add", registryImage, r.tag, digest, "owner/project")
}

// attempt runs the steps of the workflow that follow a build of the image.
func (r *releaseRun) attempt(built string) error {
	r.t.Helper()
	digest, err := r.command("image-tags.sh", "find", registryImage, r.tag)
	if err != nil {
		return err
	}
	digest = strings.TrimSpace(digest)
	if digest == "" {
		digest = built
	}
	if _, err = r.publish(); err != nil {
		return err
	}
	_, err = r.addTags(digest)
	return err
}

func (r *releaseRun) release() *fakeRelease {
	r.t.Helper()
	data, err := r.root.ReadFile("releases.json")
	require.NoError(r.t, err)
	var releases []fakeRelease
	require.NoError(r.t, json.Unmarshal(data, &releases))
	for _, release := range releases {
		if release.Tag == r.tag {
			return &release
		}
	}
	return nil
}

func (r *releaseRun) images() map[string]string {
	r.t.Helper()
	entries, err := os.ReadDir(r.dir)
	require.NoError(r.t, err)
	images := map[string]string{}
	for _, entry := range entries {
		if name, found := strings.CutPrefix(entry.Name(), "image-"); found {
			digest, readErr := r.root.ReadFile(entry.Name())
			require.NoError(r.t, readErr)
			images[name] = string(digest)
		}
	}
	return images
}

func (r *releaseRun) calls() string {
	r.t.Helper()
	data, err := r.root.ReadFile("calls.log")
	if !os.IsNotExist(err) {
		require.NoError(r.t, err)
	}
	return string(data)
}

func imageDigest(digit string) string { return "sha256:" + strings.Repeat(digit, 64) }

func TestReleaseRunFinishesAfterAFailureOfEachStep(t *testing.T) {
	for _, step := range []string{
		"list", "create", "upload client.zip", "upload project.intoto.jsonl", "upload server.tar.gz", "edit",
		"inspect 1.2.3", "create 1.2.3", "create v1.2.3", "create 1.2", "create latest",
	} {
		t.Run(step, func(t *testing.T) {
			r := newReleaseRun(t, "v1.2.3", publicRelease("v1.2.2"))
			r.write("broken", []byte(step), 0o600)
			require.Error(t, r.attempt(imageDigest("a")))

			before, tagged := r.release(), r.images()
			if before == nil || before.Draft {
				require.Empty(t, tagged, "no tag moves before the release is public")
			} else {
				require.Len(t, before.Assets, 3)
			}

			r.build("second")
			require.NoError(t, r.attempt(imageDigest("b")))
			after := r.release()
			require.False(t, after.Draft)
			require.True(t, after.Latest)
			require.Len(t, after.Assets, 3)
			if before != nil && !before.Draft {
				require.Equal(t, before, after, "the public files stay")
			}
			digest := imageDigest("b")
			if len(tagged) > 0 {
				digest = imageDigest("a")
			}
			require.Equal(t, map[string]string{"1.2.3": digest, "v1.2.3": digest, "1.2": digest, "latest": digest}, r.images())

			calls := r.calls()
			r.build("third")
			require.NoError(t, r.attempt(imageDigest("c")))
			require.Equal(t, after, r.release())
			require.Equal(t, digest, r.images()["1.2.3"])
			require.NotRegexp(t, "(?m)^(create|upload|edit|tag)", strings.TrimPrefix(r.calls(), calls), "a complete release is not written again")
		})
	}
}

func TestReleaseMovingTagsFollowTheNewestVersion(t *testing.T) {
	for name, test := range map[string]struct {
		tag       string
		published []string
		moved     []string
	}{
		"newest version":            {"v1.2.3", []string{"v1.2.2", "v1.1.9"}, []string{"1.2.3", "v1.2.3", "1.2", "latest"}},
		"fix of an older minor":     {"v1.2.3", []string{"v1.2.2", "v1.20.0"}, []string{"1.2.3", "v1.2.3", "1.2"}},
		"a newer patch came before": {"v1.2.3", []string{"v1.2.10"}, []string{"1.2.3", "v1.2.3"}},
		"prerelease":                {"v1.2.3-rc.1", []string{"v1.2.2"}, []string{"1.2.3-rc.1", "v1.2.3-rc.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			var releases []map[string]any
			for _, tag := range test.published {
				releases = append(releases, publicRelease(tag))
			}
			r := newReleaseRun(t, test.tag, releases...)
			want := map[string]string{"1.2": imageDigest("0"), "latest": imageDigest("0")}
			for tag, digest := range want {
				r.write("image-"+tag, []byte(digest), 0o600)
			}
			require.NoError(t, r.attempt(imageDigest("a")))
			for _, tag := range test.moved {
				want[tag] = imageDigest("a")
			}
			require.Equal(t, want, r.images())
			require.Equal(t, len(test.moved) == 4, r.release().Latest)
			require.Equal(t, strings.Contains(test.tag, "-"), r.release().Pre)
		})
	}
}

func TestReleaseImageTagsRefuse(t *testing.T) {
	for name, test := range map[string]struct {
		images map[string]string
		broken string
		reason string
	}{
		"another image of the version":       {images: map[string]string{"v1.2.3": imageDigest("b")}, reason: "is not replaced"},
		"two images of the version":          {images: map[string]string{"1.2.3": imageDigest("a"), "v1.2.3": imageDigest("b")}, reason: "different digests"},
		"a registry error":                   {broken: "inspect v1.2.3", reason: "cannot read"},
		"an answer that is not a digest":     {images: map[string]string{"1.2.3": "latest"}, reason: "no valid digest"},
		"an error of the published releases": {broken: "list", reason: "HTTP 502"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseRun(t, "v1.2.3")
			for tag, digest := range test.images {
				r.write("image-"+tag, []byte(digest), 0o600)
			}
			if test.broken != "" {
				r.write("broken", []byte(test.broken), 0o600)
			}
			before := r.images()
			out, err := r.addTags(imageDigest("a"))
			require.Error(t, err)
			require.Contains(t, out, test.reason)
			require.Equal(t, before, r.images())
		})
	}
	t.Run("a tag that the registry does not keep", func(t *testing.T) {
		r := newReleaseRun(t, "v1.2.3")
		r.write("lost", nil, 0o600)
		out, err := r.addTags(imageDigest("a"))
		require.Error(t, err)
		require.Contains(t, out, "has the digest none instead of")
	})
	for name, arguments := range map[string][]string{
		"no digest":  {"add", registryImage, "v1.2.3", "", "owner/project"},
		"no version": {"find", registryImage, "nightly"},
		"no mode":    {registryImage, "v1.2.3"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseRun(t, "v1.2.3")
			out, err := r.command("image-tags.sh", arguments...)
			require.Error(t, err)
			require.NotEmpty(t, out)
			require.Empty(t, r.images())
		})
	}
}

func TestReleaseDraftIsPublishedOnlyWhenComplete(t *testing.T) {
	asset := func(name string) any {
		return map[string]any{"name": name, "digest": imageDigest("0"), "state": "uploaded"}
	}
	draft := func(assets ...any) map[string]any {
		return map[string]any{"tag_name": "v1.2.3", "draft": true, "prerelease": false, "assets": assets}
	}
	t.Run("old files of a draft are replaced", func(t *testing.T) {
		r := newReleaseRun(t, "v1.2.3", draft(asset("client.zip")))
		_, err := r.publish()
		require.NoError(t, err)
		require.Len(t, r.release().Assets, 3)
		require.NotContains(t, r.calls(), "create")
	})
	for name, test := range map[string]struct {
		releases []map[string]any
		reason   string
	}{
		"unknown file in the draft": {[]map[string]any{draft(asset("other.zip"))}, "does not hold exactly"},
		"two drafts":                {[]map[string]any{draft(), draft()}, "delete all but one"},
		"public without its files":  {[]map[string]any{publicRelease("v1.2.3")}, "is not changed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseRun(t, "v1.2.3", test.releases...)
			before := r.release()
			out, err := r.publish()
			require.Error(t, err)
			require.Contains(t, out, test.reason)
			require.Equal(t, before.Draft, r.release().Draft)
			require.NotContains(t, r.calls(), "edit")
		})
	}
	for name, change := range map[string]string{
		"another content": `.digest = "` + imageDigest("0") + `"`,
		"no digest":       `.digest = null`,
		"half a file":     `.state = "starter"`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseRun(t, "v1.2.3")
			r.write("asset", []byte(`if .name == "client.zip" then `+change+` else . end`), 0o600)
			out, err := r.publish()
			require.Error(t, err)
			require.Contains(t, out, "does not hold exactly")
			require.True(t, r.release().Draft)
			require.NotContains(t, r.calls(), "edit")
		})
	}
	t.Run("a late list is read again", func(t *testing.T) {
		r := newReleaseRun(t, "v1.2.3")
		r.write("asset", []byte("empty"), 0o600)
		r.write("late", nil, 0o600)
		out, err := r.publish()
		require.NoError(t, err, out)
		require.False(t, r.release().Draft)
	})
	t.Run("no notes", func(t *testing.T) {
		r := newReleaseRun(t, "v1.2.3")
		r.write("CHANGELOG.md", []byte("## [Unreleased]\n"), 0o600)
		_, err := r.publish()
		require.Error(t, err)
		require.Empty(t, r.calls())
	})
}
