package image

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Generated unit and account contracts run in image/test-service-accounts.py
// against the exact composed image; policy and data-safety tests stay local.
func TestHardwareDeviceAccessRules(t *testing.T) {
	udev := read(t, filepath.Join(rootfsDir, "etc/udev/rules.d/60-nabos.rules"))
	i2cRule := `SUBSYSTEM=="i2c-dev", KERNEL=="i2c-1", GROUP:="nab-hardware", MODE:="0660", TAG+="systemd"`
	for _, rule := range []string{
		`SUBSYSTEM=="gpio", KERNEL=="gpiochip*", GROUP="gpio", MODE="0660"`,
		i2cRule,
	} {
		if !strings.Contains(udev, rule+"\n") {
			t.Errorf("missing hardware device access rule %s", rule)
		}
	}
	for _, line := range strings.Split(udev, "\n") {
		if !strings.HasPrefix(line, "#") && strings.Contains(line, "i2c") && line != i2cRule {
			t.Errorf("unexpected I2C access rule: %s", line)
		}
	}
}

func TestDeviceCoreSystemPolkitAccountBoundary(t *testing.T) {
	imageTools(t, "node")
	rules := read(t, filepath.Join(rootfsDir, "etc/polkit-1/rules.d/50-nabos.rules"))
	run(t, "", "node", "-e", `const assert = require('node:assert/strict');
const polkit = {Result: {YES:'yes', NO:'no', NOT_HANDLED:'not_handled'}, rules:[], addRule(f) { this.rules.push(f); }};
`+rules+`
const decide = (id, subject, unit='', verb='') => polkit.rules[0]({id,lookup:k=>({unit,verb}[k])},subject);
const core = {user:'device-core'};
for (const id of ['org.freedesktop.login1.reboot','org.freedesktop.login1.power-off', 'org.freedesktop.timedate1.set-time']) {
  assert.equal(decide(id,core),'yes');
  for (const user of ['nab-app','nab-hardware','nab-audio'])
    assert.equal(decide(id,{user}),'no');
}
for (const unit of ['linux-voice-assistant.service','ssh.service','systemd-timesyncd.service','nabos-rauc-manual.service']) {
  const id='org.freedesktop.systemd1.manage-units';
  assert.equal(decide(id,core,unit,'start'),'yes');
  assert.equal(decide(id,{user:'nab-app'},unit,'start'),'no');
  assert.equal(decide(id,core,unit,'enable'),'no');
}
for (const unit of ['nabos-select-tagtagtag.service','nabos-select-makerfaire2018.service']) {
  const id='org.freedesktop.systemd1.manage-units';
  assert.equal(decide(id,{user:'nab-app'},unit,'start'),'yes');
  for (const user of ['nab-hardware','nab-audio','device-core'])
    assert.equal(decide(id,{user},unit,'start'),'no');
  for (const verb of ['stop','restart','enable'])
    assert.equal(decide(id,{user:'nab-app'},unit,verb),'no');
  assert.equal(decide('org.freedesktop.systemd1.manage-unit-files',{user:'nab-app'},unit,'start'),'no');
}
assert.equal(decide('org.freedesktop.systemd1.manage-units',{user:'nab-app'},'nabos-select-unselected.service','start'),'no');
`)
}

func TestBoardSelectionHelper(t *testing.T) {
	dir := t.TempDir()
	raw := filepath.Join(dir, "environment")
	fake := newFakes(t, dir, map[string]string{
		"fw_printenv": `test "$*" = "-n NABOS_BOARD_PROFILE" || exit 1
cat "$RAW_ENV"`,
		"fw_setenv": `test "$#" = 2 && test "$1" = NABOS_BOARD_PROFILE || exit 1
case ${SIMULATE:-} in
	warning) echo "fsync failed" >&2 ;;
	lost) ;;
	*) echo "$2" > "$RAW_ENV" ;;
esac`,
	})
	selectBoard := func(profile, boot, simulate string) result {
		return execute(t, "", fake.env("NABOS_BOARD_PROFILE="+boot, "RUNTIME_DIRECTORY="+dir, "RAW_ENV="+raw, "SIMULATE="+simulate),
			"sh", filepath.Join(repo, "nix/runtime/select-board.sh"), profile)
	}
	for _, current := range []string{"", "invalid", "tagtagtag", "warning\nunselected"} {
		write(t, raw, current+"\n")
		if r := selectBoard("makerfaire2018", "unselected", ""); r.code == 0 || read(t, raw) != current+"\n" {
			t.Fatalf("selection overwrote %q: %+v", current, r)
		}
	}
	write(t, raw, "unselected\n")
	for _, tc := range [][3]string{{"invalid", "unselected", ""}, {"makerfaire2018", "tagtagtag", ""}, {"makerfaire2018", "unselected", "warning"}, {"makerfaire2018", "unselected", "lost"}} {
		if r := selectBoard(tc[0], tc[1], tc[2]); r.code == 0 {
			t.Fatalf("selection succeeded for %v", tc)
		}
	}
	// Competing browsers may choose different profiles. Exactly one wins,
	// retries of that profile succeed, and the loser cannot change it.
	done := make(chan result, 2)
	for _, profile := range []string{"tagtagtag", "makerfaire2018"} {
		go func() { done <- selectBoard(profile, "unselected", "") }()
	}
	if first, second := <-done, <-done; (first.code == 0) == (second.code == 0) {
		t.Fatalf("competing selections: %+v, %+v", first, second)
	}
	winner := strings.TrimSpace(read(t, raw))
	write(t, fake.log, "")
	if r := selectBoard(winner, "unselected", ""); r.code != 0 || strings.Contains(read(t, fake.log), "fw_setenv") {
		t.Fatalf("retry of selected board: %+v", r)
	}
}

func TestNetworkLockTmpfilesPreservesInode(t *testing.T) {
	imageTools(t, "systemd-tmpfiles")
	config := read(t, filepath.Join(rootfsDir, "usr/lib/tmpfiles.d/nabos.conf"))
	var lockRules string
	for _, line := range strings.Split(config, "\n") {
		if strings.Contains(line, "/run/lock/device-core") {
			// Exercise tmpfiles on an owned root. Production owners are checked
			// separately; this check needs no root or host account named nabos.
			fields := strings.Fields(line)
			if fields[0] == "d" && fields[3] != "root" || fields[0] == "f" && fields[3] != "device-core" || fields[5] != "-" {
				t.Fatalf("unsafe lock rule: %s", line)
			}
			fields[3], fields[4] = fmt.Sprint(os.Getuid()), fmt.Sprint(os.Getgid())
			lockRules += strings.Join(fields, " ") + "\n"
		}
	}
	if !strings.Contains(lockRules, "f /run/lock/device-core/network 0600") {
		t.Fatal("missing non-truncating lock file")
	}
	tmp := t.TempDir()
	conf := filepath.Join(tmp, "lock.conf")
	write(t, conf, lockRules)
	run(t, "", "systemd-tmpfiles", "--root="+tmp, "--create", conf)
	lock := filepath.Join(tmp, "run/lock/device-core/network")
	before := must(os.Stat(lock))
	write(t, lock, "must survive")
	run(t, "", "systemd-tmpfiles", "--root="+tmp, "--create", conf)
	run(t, "", "systemd-tmpfiles", "--root="+tmp, "--clean", conf)
	if !os.SameFile(before, must(os.Stat(lock))) || read(t, lock) != "must survive" {
		t.Fatal("tmpfiles replaced, truncated or cleaned the network lock")
	}
}
