package runner

// docker.go: what the runner does to the store containers when the spec names their compose project: read each
// container's memory and I/O (cgroup v2) around a condition, restart containers and drop the docker VM's page
// cache for cold runs, and flush Cassandra's memtables after a copy.

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"polystore_database/src/go/stores/conn"
	"polystore_database/src/go/stores/dbs"
)

// containerHeader are the columns of containers.csv.
var containerHeader = []string{"run", "workload", "query", "case", "placement", "model", "tuning", "phase", "service",
	"memory_current", "anon", "file", "io_rbytes", "io_rios", "oom_killed", "restart_count", "started_at"}

func (r *specRun) container(service string) string { return r.s.DockerProject + "-" + service + "-1" }

func docker(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// runningServices returns the services of the project with a running container.
func (r *specRun) runningServices(ctx context.Context) []string {
	out, err := docker(ctx, "ps", "--format", "{{.Names}}")
	if err != nil {
		fmt.Printf("docker: %v\n", err)
		return nil
	}
	names := map[string]bool{}
	for _, n := range strings.Fields(out) {
		names[n] = true
	}
	var up []string
	for _, s := range services {
		if names[r.container(s)] {
			up = append(up, s)
		}
	}
	return up
}

// cgroupStats is a container's memory (bytes in use, anonymous and file cache) and the bytes and reads it read
// from block devices.
type cgroupStats struct{ current, anon, file, ioRBytes, ioRIOs int64 }

const cgroupCmd = `cat /sys/fs/cgroup/memory.current; echo ---; cat /sys/fs/cgroup/memory.stat; echo ---; cat /sys/fs/cgroup/io.stat`

// parseCgroup reads the output of cgroupCmd.
func parseCgroup(out string) (cgroupStats, error) {
	parts := strings.Split(out, "---\n")
	if len(parts) != 3 {
		return cgroupStats{}, fmt.Errorf("cgroup: unexpected output %q", out)
	}
	var st cgroupStats
	var err error
	if st.current, err = strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64); err != nil {
		return st, fmt.Errorf("cgroup memory.current: %w", err)
	}
	sc := bufio.NewScanner(strings.NewReader(parts[1]))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		n, _ := strconv.ParseInt(f[1], 10, 64)
		switch f[0] {
		case "anon":
			st.anon = n
		case "file":
			st.file = n
		}
	}
	sc = bufio.NewScanner(strings.NewReader(parts[2]))
	for sc.Scan() {
		for _, kv := range strings.Fields(sc.Text())[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			n, _ := strconv.ParseInt(v, 10, 64)
			switch k {
			case "rbytes":
				st.ioRBytes += n
			case "rios":
				st.ioRIOs += n
			}
		}
	}
	return st, nil
}

// snapshotContainers writes each running container's cgroup numbers to containers.csv (phase before / after).
func (r *specRun) snapshotContainers(ctx context.Context, place, model, tuning, phase string) {
	if r.containers == nil {
		return
	}
	for _, s := range r.runningServices(ctx) {
		out, err := docker(ctx, "exec", r.container(s), "sh", "-c", cgroupCmd)
		if err != nil {
			fmt.Printf("docker: %s: %v\n", s, err)
			continue
		}
		st, err := parseCgroup(out)
		if err != nil {
			fmt.Printf("docker: %s: %v\n", s, err)
			continue
		}
		state, err := docker(ctx, "inspect", "-f", "{{.State.OOMKilled}} {{.RestartCount}} {{.State.StartedAt}}", r.container(s))
		fields := strings.Fields(state)
		if err != nil || len(fields) != 3 {
			fields = []string{"", "", ""}
		}
		f := func(n int64) string { return strconv.FormatInt(n, 10) }
		_ = r.containers.Write([]string{r.runID, r.wname, r.qv, r.label, place, model, tuning, phase, s,
			f(st.current), f(st.anon), f(st.file), f(st.ioRBytes), f(st.ioRIOs), fields[0], fields[1], fields[2]})
	}
	r.containers.Flush()
}

// containerState says why a store stopped answering: whether its container was OOM-killed, its exit code and
// status ("" without DockerProject or when docker cannot tell).
func (r *specRun) containerState(ctx context.Context, service string) string {
	if r.s.DockerProject == "" {
		return ""
	}
	out, err := docker(context.WithoutCancel(ctx), "inspect", "-f",
		"OOMKilled={{.State.OOMKilled}} exit={{.State.ExitCode}} status={{.State.Status}}", r.container(service))
	if err != nil {
		return ""
	}
	return " (" + service + " container: " + strings.TrimSpace(out) + ")"
}

// coldStart restarts the ColdRestart services, drops the docker VM's page cache and reopens the connections,
// so a condition starts on cold caches (Neo4j's page cache, the stores' buffers, the OS cache, the key-value
// block caches in this process).
func (r *specRun) coldStart(ctx context.Context) error {
	s := r.s
	if len(s.ColdRestart) == 0 && !s.DropOSCache {
		return nil
	}
	if len(s.ColdRestart) > 0 {
		args := []string{"restart"}
		for _, c := range s.ColdRestart {
			args = append(args, r.container(c))
		}
		if _, err := docker(ctx, args...); err != nil {
			return err
		}
	}
	if err := r.reconnect(ctx); err != nil {
		return err
	}
	if s.DropOSCache {
		// A privileged container writes the docker VM's drop_caches; the image is one the stack already has.
		img, err := docker(ctx, "inspect", "-f", "{{.Config.Image}}", r.container("neo4j"))
		if err != nil {
			return err
		}
		if _, err := docker(ctx, "run", "--rm", "--privileged", "--entrypoint", "sh", strings.TrimSpace(img), "-c",
			"sync; echo 3 > /proc/sys/vm/drop_caches"); err != nil {
			return err
		}
	}
	return nil
}

// reconnect closes the runner's connections and opens them again once every store answers (after a restart).
func (r *specRun) reconnect(ctx context.Context) error {
	_ = r.reg.Close(ctx)
	deadline := time.Now().Add(5 * time.Minute)
	for {
		reg, err := conn.NewRegistry(ctx, r.cfg)
		if err == nil {
			r.reg, r.sess = reg, dbs.NewSession(reg)
			if r.neo4jAlive(ctx) {
				return nil
			}
			err = fmt.Errorf("neo4j does not answer")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("stores did not come back after the restart: %w", err)
		}
		if reg != nil {
			_ = reg.Close(ctx)
		}
		time.Sleep(3 * time.Second)
	}
}

// flushCassandra writes Cassandra's memtables to SSTables, so reads after a copy go through its caches and files.
func (r *specRun) flushCassandra(ctx context.Context) {
	if r.cfg.Cassandra == nil {
		return
	}
	if r.s.DockerProject == "" {
		fmt.Println("cassandra: memtables not flushed after the copy (set docker_project); reads come from memory")
		return
	}
	if _, err := docker(ctx, "exec", r.container("cassandra"), "nodetool", "flush", r.cfg.Cassandra.Keyspace); err != nil {
		fmt.Printf("cassandra: flush: %v\n", err)
	}
}
