package opsremote

import (
	"slices"
	"strings"
	"testing"
)

func TestExec_Render_RefusesAnythingThatCouldLeaveTheCatalogue(t *testing.T) {
	tests := []struct {
		name string
		id   string
		args map[string]string
		want string
	}{
		{
			name: "an unknown command is answered with the catalogue",
			id:   "run_whatever",
			want: "未知的只读命令",
		},
		{
			name: "a container name carrying a shell is refused",
			id:   "docker_inspect",
			args: map[string]string{"Container": "nginx; rm -rf /"},
			want: "非法",
		},
		{
			name: "a container name carrying a substitution is refused",
			id:   "docker_inspect",
			args: map[string]string{"Container": "$(id)"},
			want: "非法",
		},
		{
			name: "a name with a newline is refused",
			id:   "unit_status",
			args: map[string]string{"Unit": "sshd\nwhoami"},
			want: "非法",
		},
		{
			name: "a relative path is refused",
			id:   "file_stat",
			args: map[string]string{"Path": "etc/nginx/nginx.conf"},
			want: "非法",
		},
		{
			name: "a file read outside the diagnostic directories is refused",
			id:   "file_read",
			args: map[string]string{"Path": "/home/user/.ssh/id_rsa"},
			want: "只允许",
		},
		{
			name: "a docker container config is refused because it carries environment secrets",
			id:   "file_read",
			args: map[string]string{"Path": "/var/lib/docker/containers/abc123/config.v2.json"},
			want: "只允许",
		},
		{
			name: "a docker volume file is refused because the probe account cannot safely read the volume tree",
			id:   "file_read",
			args: map[string]string{"Path": "/var/lib/docker/volumes/abc123/_data/data/postgresql.conf"},
			want: "只允许",
		},
		{
			name: "a file read climbing out of an allowed directory is refused",
			id:   "file_read",
			args: map[string]string{"Path": "/etc/../root/.ssh/id_rsa"},
			want: "不允许 ..",
		},
		{
			name: "a proc file outside the kernel parameter tree is refused",
			id:   "file_read",
			args: map[string]string{"Path": "/proc/1/environ"},
			want: "只允许",
		},
		{
			name: "a path with a redirection is refused",
			id:   "file_stat",
			args: map[string]string{"Path": "/etc/nginx/nginx.conf > /etc/passwd"},
			want: "非法",
		},
		{
			name: "an image reference carrying a command substitution is refused",
			id:   "image_history",
			args: map[string]string{"Image": "nginx$(id)"},
			want: "非法",
		},
		{
			name: "an image reference starting with a dash is refused",
			id:   "image_history",
			args: map[string]string{"Image": "--help"},
			want: "非法",
		},
		{
			name: "a missing image reference is refused",
			id:   "image_history",
			want: "缺少参数",
		},
		{
			name: "a missing name is refused",
			id:   "unit_logs",
			want: "缺少参数",
		},
		{
			name: "a line count outside the range is refused",
			id:   "unit_logs",
			args: map[string]string{"Unit": "sshd", "Lines": "100000"},
			want: "超出范围",
		},
		{
			name: "a non-numeric line count is refused",
			id:   "kernel_log",
			args: map[string]string{"Lines": "many"},
			want: "需要一个整数",
		},
		{
			name: "a statement rank past the catalogue limit is refused",
			id:   "pg_explain",
			args: map[string]string{"Container": "opslab-db", "Database": "shop", "Rank": "51"},
			want: "超出范围",
		},
		{
			name: "a statement rank below one is refused",
			id:   "pg_explain",
			args: map[string]string{"Container": "opslab-db", "Database": "shop", "Rank": "0"},
			want: "超出范围",
		},
		{
			name: "a statement rank carrying a shell is refused",
			id:   "pg_explain",
			args: map[string]string{"Container": "opslab-db", "Database": "shop", "Rank": "1; rm -rf /"},
			want: "需要一个整数",
		},
		{
			name: "an explanation without a database is refused",
			id:   "pg_explain",
			args: map[string]string{"Container": "opslab-db"},
			want: "缺少参数",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Render(tc.id, tc.args)
			if err == nil {
				t.Fatalf("rendered %q, want an error", got)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestExec_Render_BuildsTheCommandFromTheTemplateAndTheValidatedValue(t *testing.T) {
	tests := []struct {
		name string
		id   string
		args map[string]string
		want string
	}{
		{
			name: "a command without parameters renders its template unchanged",
			id:   "listen_ports",
			want: "ss -lntup 2>/dev/null",
		},
		{
			name: "a name lands where the template put it",
			id:   "docker_inspect",
			args: map[string]string{"Container": "opslab-broken"},
			want: "docker inspect opslab-broken --format",
		},
		{
			name: "a name given with its leading slash is normalised",
			id:   "unit_status",
			args: map[string]string{"Unit": "/sshd.service"},
			want: "systemctl status sshd.service --no-pager -l 2>&1",
		},
		{
			name: "an omitted count takes the default",
			id:   "top_cpu",
			want: "head -n 15",
		},
		{
			name: "a count inside the range is used",
			id:   "kernel_log",
			args: map[string]string{"Lines": "250"},
			want: "tail -n 250",
		},
		{
			name: "both parameters of a two-parameter command are rendered",
			id:   "unit_logs",
			args: map[string]string{"Unit": "docker.service", "Lines": "50"},
			want: "journalctl -u docker.service -n 50 --no-pager -o short-iso 2>/dev/null",
		},
		{
			name: "a path is rendered verbatim",
			id:   "file_stat",
			args: map[string]string{"Path": "/etc/nginx/nginx.conf"},
			want: "stat /etc/nginx/nginx.conf 2>&1",
		},
		{
			name: "a file read takes its default line budget and caps the bytes",
			id:   "file_read",
			args: map[string]string{"Path": "/etc/nginx/nginx.conf"},
			want: "head -c 131072 /etc/nginx/nginx.conf 2>&1 | sed -n '1,200p'",
		},
		{
			name: "a file read takes an explicit line budget",
			id:   "file_read",
			args: map[string]string{"Path": "/tmp/sre-lab-f052-l6-nginx.conf", "Lines": "40"},
			want: "sed -n '1,40p'",
		},
		{
			name: "a kernel parameter under proc sys is readable",
			id:   "file_read",
			args: map[string]string{"Path": "/proc/sys/net/core/rmem_default"},
			want: "head -c 131072 /proc/sys/net/core/rmem_default 2>&1 | sed -n '1,200p'",
		},
		{
			name: "an image reference keeps its registry, tag and digest",
			id:   "image_history",
			args: map[string]string{"Image": "ghcr.io/vx/opsagi:1.2.3@sha256:abc123"},
			want: "ghcr.io/vx/opsagi:1.2.3@sha256:abc123",
		},
		{
			name: "the package history takes its default when no count is given",
			id:   "package_history",
			want: "tail -n 40",
		},
		{
			name: "the statement rank lands in the offset that picks the statement",
			id:   "pg_explain",
			args: map[string]string{"Container": "opslab-db", "Database": "shop", "Rank": "3"},
			want: "offset 3 - 1",
		},
		{
			name: "a lock summary prints three numbers in one row",
			id:   "pg_lock_wait_summary",
			args: map[string]string{"Container": "opslab-db", "Database": "shop"},
			want: "cardinality(pg_blocking_pids(w.pid))",
		},
		{
			name: "a lock summary counts the long transactions as well",
			id:   "pg_lock_wait_summary",
			args: map[string]string{"Container": "opslab-db", "Database": "shop"},
			want: "state = 'idle in transaction'",
		},
		{
			name: "a lock list names the blocked backend and the one holding the lock",
			id:   "pg_locks",
			args: map[string]string{"Container": "opslab-db", "Database": "shop", "Lines": "20"},
			want: "pg_blocking_pids(w.pid)",
		},
		{
			name: "a lock list takes the default count when none is given",
			id:   "pg_locks",
			args: map[string]string{"Container": "opslab-db", "Database": "shop"},
			want: "limit 10",
		},
		{
			name: "a lock list says which ungranted lock the waiting backend wants",
			id:   "pg_locks",
			args: map[string]string{"Container": "opslab-db", "Database": "shop"},
			want: "left join pg_locks l on l.pid = w.pid and not l.granted",
		},
		{
			name: "an explanation plans a parameterised statement with the generic plan",
			id:   "pg_explain",
			args: map[string]string{"Container": "opslab-db", "Database": "shop", "Rank": "2"},
			want: "'explain (format text, verbose off, generic_plan) ' || query",
		},
		{
			name: "an explanation reads the statement the other postgres command ranks",
			id:   "pg_explain",
			args: map[string]string{"Container": "opslab-db", "Database": "shop", "Rank": "2"},
			want: "order by total_exec_time desc",
		},
		{
			name: "an explanation only picks statements it can explain",
			id:   "pg_explain",
			args: map[string]string{"Container": "opslab-db", "Database": "shop", "Rank": "2"},
			want: "^(select|with|insert|update|delete|values|table)",
		},
		{
			name: "a literal percent reaches the host as one percent",
			id:   "psi",
			want: `printf "%s: " "$f"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Render(tc.id, tc.args)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("command = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// An explanation that ran the statement would be a write dressed as a probe.
func TestExec_Render_ExplainsAStatementWithoutRunningIt(t *testing.T) {
	rendered, err := Render("pg_explain", map[string]string{
		"Container": "opslab-db",
		"Database":  "shop",
		"Rank":      "1",
	})

	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Contains(strings.ToLower(rendered), "analyze") {
		t.Errorf("command = %q, want no ANALYZE in it", rendered)
	}
	if !strings.Contains(rendered, "generic_plan") {
		t.Errorf("command = %q, want the generic plan so parameters need no values", rendered)
	}
}

func TestExec_Catalogue_DescribesEveryEntryAndKeepsTheOrder(t *testing.T) {
	commands := Commands()
	if len(commands) != len(catalogOrder) {
		t.Fatalf("got %d commands, want %d", len(commands), len(catalogOrder))
	}

	seen := make(map[string]bool, len(commands))
	for i, command := range commands {
		if command.ID != catalogOrder[i] {
			t.Errorf("command %d = %q, want %q", i, command.ID, catalogOrder[i])
		}
		if seen[command.ID] {
			t.Errorf("duplicate id %q", command.ID)
		}
		seen[command.ID] = true

		if command.Description == "" {
			t.Errorf("command %q has no description", command.ID)
		}
		if command.Template == "" {
			t.Errorf("command %q has no template", command.ID)
		}
		for _, param := range command.Params {
			if !strings.Contains(command.Template, "%"+param.Template+"%") {
				t.Errorf("command %q declares %s but its template never uses it", command.ID, param.Template)
			}
		}
	}

	// A command that is callable but never announced is worse than one that does
	// not exist: the model is told the catalogue is smaller than it is, while the
	// validator keeps accepting an id nobody was shown.
	for id := range catalog {
		if !slices.Contains(catalogOrder, id) {
			t.Errorf("catalogue entry %q is callable through Lookup but missing from catalogOrder, so no prompt lists it", id)
		}
	}
}

func TestRenderWatch_RepeatsOneCatalogueCommandAcrossTheWindow(t *testing.T) {
	t.Parallel()

	rendered, err := RenderWatch("mysql_connections", map[string]string{"Container": "wp-db"}, 5, 3)
	if err != nil {
		t.Fatalf("watch refused: %v", err)
	}

	for _, want := range []string{"seq 1 5", "sleep 3", "show variables like", "docker exec wp-db"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("watch %q does not carry %q", rendered, want)
		}
	}
	if strings.Contains(rendered, "%Container%") {
		t.Errorf("watch %q still carries an unrendered placeholder", rendered)
	}
	if got := strings.Count(rendered, "docker exec"); got != 1 {
		t.Errorf("the loop body appears %d times, want the command once inside the loop", got)
	}
}

func TestRenderWatch_RefusesAWindowNobodyIsWatching(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		samples  int
		interval int
		want     string
	}{
		{name: "one sample is not a series", samples: 1, interval: 1, want: "至少 2 次"},
		{name: "too many samples", samples: 31, interval: 1, want: "最多 30 次"},
		{name: "zero interval", samples: 2, interval: 0, want: "至少 1 秒"},
		{name: "interval too long", samples: 2, interval: 31, want: "最多 30 秒"},
		{name: "window too long", samples: 30, interval: 30, want: "超过上限 300 秒"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, err := RenderWatch("load", nil, tc.samples, tc.interval); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to say %q", err, tc.want)
			}
		})
	}
}

func TestRenderWatch_RefusesACommandThatIsNotInTheCatalogue(t *testing.T) {
	t.Parallel()

	if _, err := RenderWatch("run_rm_rf", nil, 3, 1); err == nil || !strings.Contains(err.Error(), "未知的只读命令") {
		t.Fatalf("error = %v, want the catalogue refusal", err)
	}
}

func TestExec_Render_DockerInspectCarriesStateErrorHealthEntrypointAndPortBindings(t *testing.T) {
	t.Parallel()

	rendered, err := Render("docker_inspect", map[string]string{"Container": "api-1"})
	if err != nil {
		t.Fatalf("docker_inspect refused: %v", err)
	}

	for _, want := range []string{
		`"error":{{json .State.Error}}`,
		`"health":"{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}"`,
		`"entrypoint":{{json .Config.Entrypoint}}`,
		`"port_bindings":{{json .HostConfig.PortBindings}}`,
		`"links":{{json .HostConfig.Links}}`,
		`"log_opts":{{json .HostConfig.LogConfig.Config}}`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("docker_inspect template does not carry %q: %s", want, rendered)
		}
	}
}

func TestExec_CatalogueMemoryPinsTheCLocale(t *testing.T) {
	t.Parallel()

	command, ok := Lookup("memory")
	if !ok {
		t.Fatal("the memory command is missing from the catalogue")
	}
	if !strings.Contains(command.Template, "LC_ALL=C free -m") {
		t.Errorf("memory template does not pin the C locale: %s", command.Template)
	}
}

func TestExec_Render_PGSettingsReadsTheTuningKnobsThroughTheContainer(t *testing.T) {
	t.Parallel()

	rendered, err := Render("pg_settings", map[string]string{
		"Container": "sre-lab-t041-l5",
		"Database":  "postgres",
	})
	if err != nil {
		t.Fatalf("pg_settings refused: %v", err)
	}

	for _, want := range []string{
		"docker exec sre-lab-t041-l5 psql",
		"-d postgres",
		"from pg_settings",
		"shared_buffers",
		"work_mem",
		"max_connections",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("pg_settings template does not carry %q: %s", want, rendered)
		}
	}
}
