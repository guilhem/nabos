package image

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeMetrics(t *testing.T) {
	fake := newFakes(t, t.TempDir(), map[string]string{
		"systemctl": `echo 'InvocationID=one'
if test -f "$BASE/after"; then
    echo CPUUsageNSec=1500000000
    test -z "$RESTART" || echo InvocationID=two
else
    echo CPUUsageNSec=500000000
fi
echo MemoryCurrent=12345678`,
		"sleep": `echo '110.00 80.00' > "$BASE/proc/uptime"
echo '0 0 0 0 1 0 104 0 0 0 0' > "$BASE/sys/block/mmcblk0/stat"
touch "$BASE/after"`,
	})
	for _, restart := range []string{"", "yes"} {
		dir := t.TempDir()
		for _, sub := range []string{"proc", "sys/block/mmcblk0"} {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0755); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(dir, "proc/uptime"), "100.00 70.00\n")
		write(t, filepath.Join(dir, "sys/block/mmcblk0/stat"), "0 0 0 0 0 0 100 0 0 0 0\n")
		r := execute(t, "", fake.env("BASE="+dir, "NABOS_METRICS_ROOT="+dir, "RESTART="+restart), "bash", filepath.Join(imageDir, "measure-runtime.sh"), "10")
		if restart != "" {
			if r.code == 0 || !strings.Contains(r.stderr, "restarted") {
				t.Fatal("accepted interrupted sample", r)
			}
			continue
		}
		if r.code != 0 || !strings.Contains(r.stdout, "written_bytes=2048") {
			t.Fatal(r)
		}
		for _, unit := range []string{"nabos", "nab-hardware", "device-core"} {
			if !strings.Contains(r.stdout, unit+".service cpu_pct=10.00 memory_bytes=12345678") {
				t.Fatal(r.stdout)
			}
		}
	}
}
