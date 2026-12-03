package daemon

import "testing"

const testRealHome = "/var/lib/sandbox/sandboxes/0a1b/home"

func useHome(t *testing.T, realHome string, rewriteCommands bool) {
	t.Helper()
	if err := SetHome(realHome, rewriteCommands); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { homeMapping.Store(nil) })
}

func TestSetHomeRejectsUnsafeHome(t *testing.T) {
	for _, home := range []string{"relative/home", "/data/../home", "/data/home/", "/data/my home", "/data/$HOME", "/data/a;b"} {
		if err := SetHome(home, true); err == nil {
			t.Errorf("SetHome(%q) gave no error", home)
		}
	}
	if homeMapping.Load() != nil {
		t.Fatal("a rejected home changed the mapping")
	}
}

func TestSetHomeContractHomeRemovesMapping(t *testing.T) {
	useHome(t, testRealHome, true)
	for _, home := range []string{"", ContractHome} {
		if err := SetHome(home, true); err != nil {
			t.Fatal(err)
		}
		if got := homeDirectory(); got != ContractHome {
			t.Errorf("SetHome(%q): home = %q", home, got)
		}
	}
}

func TestResolvePathMapsContractHome(t *testing.T) {
	useHome(t, testRealHome, true)
	for input, want := range map[string]string{
		"/home/user":                 testRealHome,
		"/home/user/":                testRealHome,
		"/home/user/a/b.txt":         testRealHome + "/a/b.txt",
		"home/user/a.txt":            testRealHome + "/a.txt",
		"/home/user/a/../b.txt":      testRealHome + "/b.txt",
		"/home/user/../user/b.txt":   testRealHome + "/b.txt",
		"/home/user/../../etc/hosts": "/etc/hosts",
		"/home/username/a.txt":       "/home/username/a.txt",
		"/home":                      "/home",
		"/etc/hosts":                 "/etc/hosts",
		testRealHome + "/a.txt":      testRealHome + "/a.txt",
	} {
		if got := resolvePath(input); got != want {
			t.Errorf("resolvePath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestResolvePathWithoutMapping(t *testing.T) {
	if got := resolvePath("/home/user/a.txt"); got != "/home/user/a.txt" {
		t.Errorf("got %q", got)
	}
}

func TestRewriteCommand(t *testing.T) {
	useHome(t, testRealHome, true)
	for input, want := range map[string]string{
		"cd /home/user/workspace && npm i":    "cd " + testRealHome + "/workspace && npm i",
		"ls /home/user":                       "ls " + testRealHome,
		`cat "/home/user/a b.txt"`:            `cat "` + testRealHome + `/a b.txt"`,
		"PATH=/home/user/bin:/home/user/x:$P": "PATH=" + testRealHome + "/bin:" + testRealHome + "/x:$P",
		"ls /home/user;ls /home/user|wc":      "ls " + testRealHome + ";ls " + testRealHome + "|wc",
		"ls /home/username":                   "ls /home/username",
		"ls /home/user-backup":                "ls /home/user-backup",
		"ls /home/user.old":                   "ls /home/user.old",
		"ls /mnt/home/user/a":                 "ls /mnt/home/user/a",
		"ls ./home/user/a":                    "ls ./home/user/a",
		"ls x/home/user":                      "ls x/home/user",
		"echo ~/a && echo $HOME":              "echo ~/a && echo $HOME",
		"":                                    "",
	} {
		if got := rewriteCommand(input); got != want {
			t.Errorf("rewriteCommand(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestRewriteCommandCanBeOff(t *testing.T) {
	useHome(t, testRealHome, false)
	if got := rewriteCommand("ls /home/user"); got != "ls /home/user" {
		t.Errorf("command was rewritten: %q", got)
	}
	if got := rewriteEnvValue("/home/user/bin"); got != testRealHome+"/bin" {
		t.Errorf("environment value = %q", got)
	}
}

func TestRewriteWithoutMapping(t *testing.T) {
	if got := rewriteCommand("ls /home/user"); got != "ls /home/user" {
		t.Errorf("got %q", got)
	}
	if got := rewriteEnvValue("/home/user"); got != "/home/user" {
		t.Errorf("got %q", got)
	}
}

func TestCommandEnvironmentUsesRealHome(t *testing.T) {
	useHome(t, testRealHome, true)
	t.Setenv("TMPDIR", "/var/lib/sandbox/tmp")
	environment := commandEnvironment([]string{"A=/home/user/x", "B=plain"})
	want := []string{
		"HOME=" + testRealHome,
		"PATH=" + testRealHome + "/venv/bin:" + testRealHome + "/.npm-global/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"TMPDIR=/var/lib/sandbox/tmp",
		"A=" + testRealHome + "/x",
		"B=plain",
	}
	if len(environment) != len(want) {
		t.Fatalf("got %v", environment)
	}
	for i := range want {
		if environment[i] != want[i] {
			t.Errorf("entry %d = %q, want %q", i, environment[i], want[i])
		}
	}
}
