package firecracker

import (
	"strings"
	"testing"
)

func TestDefaultsTiers(t *testing.T) {
	cfg := Defaults("/data", "/run")
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("Defaults не проходят проверку: %v", err)
	}
	for _, name := range []string{"small", "standard", "large"} {
		if _, ok := cfg.Tiers[name]; !ok {
			t.Fatalf("в Defaults нет тира %q", name)
		}
	}
	s, std, l := cfg.Tiers["small"], cfg.Tiers["standard"], cfg.Tiers["large"]
	if s.VCPUs > std.VCPUs || std.VCPUs > l.VCPUs {
		t.Errorf("vCPU тиров не монотонны: small=%d standard=%d large=%d", s.VCPUs, std.VCPUs, l.VCPUs)
	}
	if s.MemMiB >= std.MemMiB || std.MemMiB >= l.MemMiB {
		t.Errorf("память тиров не растёт: small=%d standard=%d large=%d", s.MemMiB, std.MemMiB, l.MemMiB)
	}
	if s.LabDiskMiB >= std.LabDiskMiB || std.LabDiskMiB >= l.LabDiskMiB {
		t.Errorf("диск тиров не растёт: small=%d standard=%d large=%d", s.LabDiskMiB, std.LabDiskMiB, l.LabDiskMiB)
	}
}

func TestValidateConfig(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"нет тиров", func(c *Config) { c.Tiers = nil }},
		{"нет standard", func(c *Config) { delete(c.Tiers, "standard") }},
		{"плохое имя тира", func(c *Config) { c.Tiers["../evil"] = Profile{1, 512, 512} }},
		{"vCPU 0", func(c *Config) { c.Tiers["small"] = Profile{0, 512, 512} }},
		{"нечётный vCPU 3", func(c *Config) { c.Tiers["standard"] = Profile{3, 1024, 1024} }},
		{"vCPU выше потолка", func(c *Config) { c.Tiers["large"] = Profile{8, 2048, 2048} }},
		{"память ниже минимума", func(c *Config) { c.Tiers["small"] = Profile{1, 128, 512} }},
		{"память выше потолка", func(c *Config) { c.Tiers["large"] = Profile{2, 8192, 2048} }},
		{"диск меньше 512 MiB", func(c *Config) { c.Tiers["small"] = Profile{1, 512, 256} }},
		{"диск выше потолка", func(c *Config) { c.Tiers["large"] = Profile{2, 2048, 8192} }},
		{"нулевой лимит скорости диска", func(c *Config) { c.DiskBytesPerSec = 0 }},
		{"нулевой лимит IOPS", func(c *Config) { c.DiskOpsPerSec = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults("/data", "/run")
			tc.mutate(&cfg)
			if err := validateConfig(cfg); err == nil {
				t.Fatalf("ожидали ошибку для случая %q", tc.name)
			}
		})
	}
}

func TestResolveTier(t *testing.T) {
	cfg := Defaults("/data", "/run")
	p := &Provider{cfg: cfg}

	got, err := p.resolve("")
	if err != nil || got != cfg.Tiers["standard"] {
		t.Fatalf("пустой тир: got=%+v err=%v, ждали standard=%+v", got, err, cfg.Tiers["standard"])
	}
	for _, name := range []string{"small", "standard", "large"} {
		got, err := p.resolve(name)
		if err != nil || got != cfg.Tiers[name] {
			t.Fatalf("тир %q: got=%+v err=%v", name, got, err)
		}
	}
	if _, err := p.resolve("huge"); err == nil {
		t.Fatal("неизвестный тир должен возвращать ошибку")
	}
}

// Держит инвариант изоляции (ADR 0003, ADR 0014): без сети и MMDS, read-only корень,
// ограничители на обоих дисках и точное соответствие machine-config профилю.
func TestVMConfig(t *testing.T) {
	cfg := Defaults("/data", "/run")
	for name, prof := range cfg.Tiers {
		t.Run(name, func(t *testing.T) {
			vm := vmConfig(cfg, prof, "/img/root.ext4", "/run/lab.ext4", "/run/v.sock")
			if _, ok := vm["network-interfaces"]; ok {
				t.Fatal("в vmConfig появился network-interfaces")
			}
			if _, ok := vm["mmds"]; ok {
				t.Fatal("в vmConfig появился mmds")
			}
			if _, ok := vm["mmds-config"]; ok {
				t.Fatal("в vmConfig появился mmds-config")
			}
			mc := vm["machine-config"].(map[string]any)
			if mc["vcpu_count"] != prof.VCPUs || mc["mem_size_mib"] != prof.MemMiB {
				t.Fatalf("machine-config=%+v, ждали vCPU=%d MemMiB=%d", mc, prof.VCPUs, prof.MemMiB)
			}
			bootArgs := vm["boot-source"].(map[string]any)["boot_args"].(string)
			for _, want := range []string{"8250.nr_uarts=0", "ro ", "init=/sbin/lab-init", "panic=1", "pci=off"} {
				if !strings.Contains(bootArgs, want) {
					t.Errorf("в boot_args %q нет %q", bootArgs, want)
				}
			}
			if strings.Contains(bootArgs, "console=ttyS0") {
				t.Errorf("serial-консоль должна быть выключена: %q", bootArgs)
			}
			ent := vm["entropy"].(map[string]any)
			elim, ok := ent["rate_limiter"].(map[string]any)
			if !ok {
				t.Fatal("у entropy нет rate_limiter")
			}
			if elim["bandwidth"].(map[string]any)["size"].(int64) <= 0 || elim["ops"].(map[string]any)["size"].(int64) <= 0 {
				t.Fatalf("нулевой rate_limiter у entropy: %+v", elim)
			}
			drives := vm["drives"].([]map[string]any)
			if len(drives) != 2 {
				t.Fatalf("ждали 2 диска, получили %d", len(drives))
			}
			if drives[0]["drive_id"] != "root" || drives[0]["is_read_only"] != true {
				t.Errorf("диск root должен быть read-only: %+v", drives[0])
			}
			if drives[1]["drive_id"] != "lab" || drives[1]["is_read_only"] != false {
				t.Errorf("диск lab должен быть read-write: %+v", drives[1])
			}
			for _, d := range drives {
				lim, ok := d["rate_limiter"].(map[string]any)
				if !ok {
					t.Fatalf("у диска %v нет rate_limiter", d["drive_id"])
				}
				bw := lim["bandwidth"].(map[string]any)["size"].(int64)
				ops := lim["ops"].(map[string]any)["size"].(int64)
				if bw <= 0 || ops <= 0 {
					t.Errorf("нулевой rate_limiter у диска %v: bw=%d ops=%d", d["drive_id"], bw, ops)
				}
			}
		})
	}
}
