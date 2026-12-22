//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// On a server with Docker, pgstash normally runs as root, and the restored
// files belong to the postgres account of the image. This runs it that way in
// a container that controls the same Docker daemon.
func TestDockerAsRoot(t *testing.T) {
	for _, image := range []string{"postgres:18", "postgres:18.6-alpine"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, image, 1)
			host, vol := s.container+"-host", s.container+"-vol"
			mustDocker(t, "volume", "create", vol)
			t.Cleanup(func() { docker("volume", "rm", "-f", vol) })
			// Paths must be the same for pgstash and for the Docker daemon.
			dir := mustDocker(t, "volume", "inspect", "-f", "{{.Mountpoint}}", vol)
			mustDocker(t, "run", "-d", "--init", "--name", host, "--network", runID, "-v", "/var/run/docker.sock:/var/run/docker.sock",
				"-v", vol+":"+dir, "--entrypoint", "sleep", "docker:cli", "1000")
			t.Cleanup(func() { docker("rm", "-f", "-v", host) })
			conf, _ := os.ReadFile(s.config)
			text := strings.ReplaceAll(strings.ReplaceAll(string(conf), s3Addr, s3Name+":8333"), s.dir, dir)
			f := filepath.Join(s.dir, "root.toml")
			os.WriteFile(f, []byte(text), 0o600)
			mustDocker(t, "cp", linuxBin, host+":/usr/local/bin/pgstash")
			for _, n := range []string{"root.toml", "secret", "pgpass", "key0.txt"} {
				mustDocker(t, "cp", filepath.Join(s.dir, n), host+":"+dir+"/"+n)
			}
			mustDocker(t, "exec", host, "sh", "-c", "chown root "+dir+"/*")
			run := func(args string) string {
				t.Helper()
				return mustDocker(t, "exec", "-w", dir, host, "sh", "-c", "pgstash "+args+" --config root.toml")
			}
			run("backup " + s.name)
			s.expectClean()
			out := run("restore " + s.name + " --key key0.txt --to restored --min-free-gb 0.5 --docker-image " + image)
			if !strings.Contains(out, "without errors") {
				t.Error(out)
			}
			owner := mustDocker(t, "exec", host, "stat", "-c", "%u %a", dir+"/restored")
			want := mustDocker(t, "exec", s.container, "id", "-u", "postgres") + " 700"
			if owner != want {
				t.Errorf("owner and mode are %q, want %q", owner, want)
			}
		})
	}
}
