package services

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/thinkbig1979/capstan/backend/internal/models"
)

// A seeded corpus of env files for the masking changes of agent-os-caeh,
// h4ts, 3mjw, vq3i, czik, f3a5 and 0mwy. It calls only functions that exist
// before those changes too, so it runs on both SHAs: with
// MASK2_CORPUS_WRITE=<file> it records every output, and with
// MASK2_CORPUS_CHECK=<file> (recorded on the base) it checks that each new
// output hides a superset of the recorded one. With neither it checks only
// what holds on its own: no masker panics, and MaskSecrets keeps the line
// count, over a sample that reaches every statement the full corpus reaches
// (see the test). The leak, fragment and superset checks need a recording.

var corpusKeysMask2 = []string{
	"TZ", "NOTES", "DB_PASSWORD", "API_TOKEN", "BACKUP", "JSONCFG", "export X",
	"BAD KEY", "TLS_KEY", "MSG", "IMAGE", "# OLD_SECRET",
}

var corpusValuesMask2 = []string{
	"UTC", "SEKRITa1", `"SEKRITb2"`, `'SEKRITc3'`, `"open`, `close"`, `'a`, `b'`,
	"https://u:SEKRITd4@h/x", "https://p/?url=https://u:SEKRITe5@h",
	"https://p/?url=https%3A%2F%2Fu%3ASEKRITf6%40h", "sftp:user:SEKRITg7@host:/p",
	"user:SEKRITh8@host", `{"password":"SEKRITi9"}`, "nginx:1.25@sha256:abcd",
	`"SEKRIT\"j10"`, "${REF}", "rest:rest:https://u:SEKRITk11@h", "x # c",
	"y # https://u:SEKRITl12@h", "s3:KEY:SEKRITm13@minio/b",
}

// plantedSecretsMask2 is each secret the corpus values plant, as written.
var plantedSecretsMask2 = func() []string {
	var out []string
	for _, v := range corpusValuesMask2 {
		out = append(out, plantedSecretRe75hd.FindAllString(v, -1)...)
	}
	return out
}()

var plantedSecretRe75hd = regexp.MustCompile(`SEKRIT(?:\\")?[a-z]+[0-9]+`)

// fragmentLeak75hd is the first 4-byte fragment of a planted secret that got
// holds more often than base, or "" (agent-os-75hd item 4): counting the
// whole "SEKRIT" prefix missed a leak of a secret's tail.
func fragmentLeak75hd(base, got string) string {
	for _, sec := range plantedSecretsMask2 {
		for i := 0; i+4 <= len(sec); i++ {
			if f := sec[i : i+4]; strings.Count(got, f) > strings.Count(base, f) {
				return f
			}
		}
	}
	return ""
}

var corpusSepsMask2 = []string{"=", ": ", ":", " = "}

func corpusEnvMask2(rng *rand.Rand) string {
	env, _ := corpusEnvStatementsMask2(rng)
	return env
}

// corpusEnvStatementsMask2 is corpusEnvMask2 plus the key, separator and
// value of each statement it wrote, joined by "|". It draws from rng exactly
// as corpusEnvMask2 always has, so recorded corpora stay valid.
func corpusEnvStatementsMask2(rng *rand.Rand) (string, []string) {
	var b strings.Builder
	var stmts []string
	for l := 1 + rng.Intn(6); l > 0; l-- {
		for st := 1 + rng.Intn(2); st > 0; st-- {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString(" ")
			}
			k := corpusKeysMask2[rng.Intn(len(corpusKeysMask2))]
			sep := corpusSepsMask2[rng.Intn(len(corpusSepsMask2))]
			v := corpusValuesMask2[rng.Intn(len(corpusValuesMask2))]
			b.WriteString(k + sep + v)
			stmts = append(stmts, k+"|"+sep+"|"+v)
		}
		b.WriteString("\n")
	}
	return b.String(), stmts
}

// corpusOutputsMask2 is every masked view of one env file, by name.
func corpusOutputsMask2(t *testing.T, env string) map[string]string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600))
	secrets := StackSecretValues(models.Stack{Directory: dir, ProjectName: "p"}, "")
	echo := "output: " + strings.ReplaceAll(env, "\n", " | ")
	diff := fmt.Sprintf("diff --git a/.env b/.env\n--- a/.env\n+++ b/.env\n@@ -1,%d +1 @@\n", strings.Count(env, "\n")+1)
	for _, l := range strings.Split(env, "\n") {
		diff += "-" + l + "\n"
	}
	diff += "+TZ=UTC"
	out := map[string]string{
		"composeOutput":     redactComposeOutput(echo, secrets),
		"composeOutputLine": redactComposeOutput(env, secrets),
		"urlInText":         RedactURLUserinfoInText(env),
		"historyDiff":       MaskFullContextDiff(diff, nil),
		"historyDiffSecret": MaskFullContextDiff(diff, secrets),
	}
	for name, path := range map[string]string{"maskEnv": ".env", "maskCompose": "compose.yml", "maskText": ""} {
		masked, _ := MaskSecrets(env, path, nil)
		out[name] = masked
		masked, _ = MaskSecrets(env, path, secrets)
		out[name+"Secrets"] = masked
	}
	return out
}

type corpusRecordMask2 struct {
	Env string            `json:"env"`
	Out map[string]string `json:"out"`
}

func TestMaskCorpus_mask2_SupersetOfBase(t *testing.T) {
	// Not a TotalAlloc measurement (allocBytes), so it may overlap others.
	t.Parallel()
	writePath, checkPath := os.Getenv("MASK2_CORPUS_WRITE"), os.Getenv("MASK2_CORPUS_CHECK")
	// With no recording the only real check is the line count, and it can
	// break for one statement shape alone (rv-dm-v3e2 planted exactly that),
	// so the sample is every corpusSampleStride-th case plus every case that
	// holds a statement no kept case has yet. Every case is still drawn, so
	// the rng and the recorded corpus stay the same.
	sample := writePath == "" && checkPath == ""
	sampledStmts, allStmts := map[string]bool{}, map[string]bool{}
	kept := 0
	var base []corpusRecordMask2
	if checkPath != "" {
		f, err := os.Open(checkPath) //nolint:gosec // G304: a test fixture path from the person running it
		require.NoError(t, err)
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var r corpusRecordMask2
			require.NoError(t, json.Unmarshal(sc.Bytes(), &r))
			base = append(base, r)
		}
		require.NoError(t, sc.Err())
		require.NoError(t, f.Close())
	}
	var w *bufio.Writer
	if writePath != "" {
		f, err := os.Create(writePath) //nolint:gosec // G304: as above
		require.NoError(t, err)
		w = bufio.NewWriter(f)
		defer func() { require.NoError(t, w.Flush()); require.NoError(t, f.Close()) }()
	}

	rng := rand.New(rand.NewSource(0x3a52)) //nolint:gosec // G404: a fixed seed keeps the corpus reproducible; nothing here is a secret
	const cases = 4000
	compared, differed, violations, leaks, fragLeaks := 0, map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	firstViolation := map[string]string{}
	for c := 0; c < cases; c++ {
		env, stmts := corpusEnvStatementsMask2(rng)
		if sample {
			keep := c%corpusSampleStride == 0
			for _, st := range stmts {
				allStmts[st] = true
				keep = keep || !sampledStmts[st]
			}
			if !keep {
				continue
			}
			for _, st := range stmts {
				sampledStmts[st] = true
			}
			kept++
		}
		out := corpusOutputsMask2(t, env)
		for _, name := range []string{"maskEnv", "maskCompose", "maskText"} {
			require.Equal(t, strings.Count(env, "\n"), strings.Count(out[name], "\n"), "MaskSecrets keeps the line count: %q", env)
		}
		if w != nil {
			line, err := json.Marshal(corpusRecordMask2{Env: env, Out: out})
			require.NoError(t, err)
			_, err = w.Write(append(line, '\n'))
			require.NoError(t, err)
		}
		if base == nil {
			continue
		}
		require.Less(t, c, len(base))
		require.Equal(t, base[c].Env, env, "the corpus must be the recorded one")
		compared++
		for name, got := range out {
			old := base[c].Out[name]
			if got != old {
				differed[name]++
			}
			// Every corpus secret holds "SEKRIT": more of them shown is a
			// secret shown, not only a scheme, host or quote.
			if strings.Count(got, "SEKRIT") > strings.Count(old, "SEKRIT") {
				leaks[name]++
				if firstViolation["LEAK "+name] == "" {
					firstViolation["LEAK "+name] = fmt.Sprintf("env=%q base=%q got=%q", env, old, got)
				}
			}
			if f := fragmentLeak75hd(old, got); f != "" {
				fragLeaks[name]++
				if firstViolation["FRAGMENT "+name] == "" {
					firstViolation["FRAGMENT "+name] = fmt.Sprintf("fragment %q: env=%q base=%q got=%q", f, env, old, got)
				}
			}
			if seg, ok := showsWhatBaseHidMask2(old, got); !ok {
				violations[name]++
				if firstViolation[name] == "" {
					firstViolation[name] = fmt.Sprintf("shows %q: env=%q base=%q got=%q", seg, env, old, got)
				}
			}
		}
	}
	if sample {
		// Holds by construction; it fails if the keep rule above is weakened.
		require.Len(t, sampledStmts, len(allStmts), "the sample lost a statement the full corpus reaches")
		require.Len(t, allStmts, len(corpusKeysMask2)*len(corpusSepsMask2)*len(corpusValuesMask2), "control: the full corpus reaches every statement")
	}
	t.Logf("cases=%d sampled=%d statements=%d compared=%d differed=%v violations=%v leaks=%v fragmentLeaks=%v", cases, kept, len(sampledStmts), compared, differed, violations, leaks, fragLeaks)
	for name, v := range firstViolation {
		t.Logf("first %s: %s", name, v)
	}
	// A violation without a leak shows only structure the base masked along
	// with a credential: where the base hid a whole "sftp:u:pw@h:/p" value,
	// the new URL pass stars its userinfo first and a later pass then sees no
	// credential left, so "sftp:" and "@h:/p" show, as they always did for an
	// https:// URL (agent-os-vq3i). Those are logged; a secret shown fails.
	require.Empty(t, leaks)
	require.Empty(t, fragLeaks)
}

func TestPlantedSecretsMask2_75hd(t *testing.T) {
	require.Len(t, plantedSecretsMask2, 13, "%q", plantedSecretsMask2)
	require.Contains(t, plantedSecretsMask2, `SEKRIT\"j10`)
}

// showsWhatBaseHidMask2 reports the first piece of got, between its
// placeholders, that base does not show in the same order, and ok=false;
// ok=true when there is none.
func showsWhatBaseHidMask2(base, got string) (string, bool) {
	rest := base
	for _, seg := range strings.Split(got, userinfoPlaceholder) {
		i := strings.Index(rest, seg)
		if i < 0 {
			return seg, false
		}
		rest = rest[i+len(seg):]
	}
	return "", true
}
