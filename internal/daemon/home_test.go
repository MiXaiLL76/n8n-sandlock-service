package daemon

import "testing"

const testRealHome = "/var/lib/sandbox/sandboxes/0a1b/home"

func useHome(t *testing.T, realHome string, rewriteCommands bool) {
	t.Helper()
	if err := SetHome(realHome, rewriteCommands, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { homeMapping.Store(nil) })
}

func TestSetHomeRejectsUnsafeHome(t *testing.T) {
	for _, home := range []string{"relative/home", "/data/../home", "/data/home/", "/data/my home", "/data/$HOME", "/data/a;b"} {
		if err := SetHome(home, true, true); err == nil {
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
		if err := SetHome(home, true, true); err != nil {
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

func TestContractTextNamesTheContractHome(t *testing.T) {
	if got := toContractText("open " + testRealHome + "/a.txt: no such file"); got != "open "+testRealHome+"/a.txt: no such file" {
		t.Errorf("without a mapping: %q", got)
	}
	useHome(t, testRealHome, true)
	for text, want := range map[string]string{
		"open " + testRealHome + "/a.txt: no such file":   "open /home/user/a.txt: no such file",
		"readdir " + testRealHome + ": permission denied": "readdir /home/user: permission denied",
		testRealHome: "/home/user",
		"copy " + testRealHome + "/a to " + testRealHome + "/b": "copy /home/user/a to /home/user/b",
		"open " + testRealHome + "work/a.txt":                   "open " + testRealHome + "work/a.txt",
		"open /etc/shadow: permission denied":                   "open /etc/shadow: permission denied",
	} {
		if got := toContractText(text); got != want {
			t.Errorf("toContractText(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestContractHomeBelow(t *testing.T) {
	if _, above := contractHomeBelow("/"); above {
		t.Error("without a mapping, / is above the home")
	}
	if got := defaultListDirectory(); got != "/" {
		t.Errorf("without a mapping, the list default is %q", got)
	}
	useHome(t, testRealHome, true)
	for directory, want := range map[string]string{"/": "home/user", "/home": "user"} {
		if got, above := contractHomeBelow(directory); !above || got != want {
			t.Errorf("contractHomeBelow(%q) = %q, %v", directory, got, above)
		}
	}
	for _, directory := range []string{"/home/user", "/home/user/a", "/hom", "/etc", testRealHome} {
		if got, above := contractHomeBelow(directory); above {
			t.Errorf("contractHomeBelow(%q) = %q, true", directory, got)
		}
	}
	if got := defaultListDirectory(); got != ContractHome {
		t.Errorf("the list default is %q", got)
	}
}

func TestRewriteOutput(t *testing.T) {
	if got := rewriteOutput(testRealHome + "\n"); got != testRealHome+"\n" {
		t.Errorf("without a mapping: %q", got)
	}
	useHome(t, testRealHome, true)
	for text, want := range map[string]string{
		testRealHome + "\n":                    "/home/user\n",
		testRealHome + "/workspace\n":          "/home/user/workspace\n",
		"prefix=" + testRealHome + "/.npm\n":   "prefix=/home/user/.npm\n",
		testRealHome + ":" + testRealHome:      "/home/user:/home/user",
		testRealHome + "2/workspace\n":         testRealHome + "2/workspace\n",
		"/mnt" + testRealHome + "/a\n":         "/mnt" + testRealHome + "/a\n",
		"/var/lib/sandbox/sandboxes/ffff/home": "/var/lib/sandbox/sandboxes/ffff/home",
		"plain\n":                              "plain\n",
	} {
		if got := rewriteOutput(text); got != want {
			t.Errorf("rewriteOutput(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestRewriteOutputCanBeOff(t *testing.T) {
	if err := SetHome(testRealHome, true, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { homeMapping.Store(nil) })
	if got := rewriteOutput(testRealHome + "\n"); got != testRealHome+"\n" {
		t.Errorf("output was rewritten: %q", got)
	}
	if got := toContractText("open " + testRealHome + "/a"); got != "open /home/user/a" {
		t.Errorf("error text = %q", got)
	}
}
