package bench

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

// fakeOutputEnv makes this test binary act as a failing benchmark binary that
// prints the variable's value.
const fakeOutputEnv = "HOTSYM_TEST_FAKE_OUTPUT"

func TestMain(m *testing.M) {
	if out, ok := os.LookupEnv(fakeOutputEnv); ok {
		fmt.Print(out)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// runFailing returns the error of a benchmark binary that prints out and fails.
func runFailing(t *testing.T, out string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeOutputEnv, out)
	_, err = binary{path: exe, dir: t.TempDir()}.run(context.Background())
	if err == nil {
		t.Fatal("run succeeded, want an error")
	}
	return err.Error()
}

// passingLines returns n benchmark result lines, numbered from 0.
func passingLines(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "BenchmarkParse/size-%03d-8 \t  153846\t      7811 ns/op\t     512 B/op\t       4 allocs/op\n", i)
	}
	return b.String()
}

func TestRunErrorKeepsEarlyFailure(t *testing.T) {
	passing := passingLines(60)
	if len(passing) <= 3*1024 {
		t.Fatalf("passing output is only %d bytes", len(passing))
	}
	const header = "goos: linux\ngoarch: amd64\npkg: example.com/mod/parse\n"

	tests := []struct {
		name, failure string
		want          []string
	}{
		{
			name:    "failed benchmark",
			failure: "BenchmarkParse/invalid-8 \t--- FAIL: BenchmarkParse/invalid-8\n    parse_test.go:42: unexpected EOF\n",
			want:    []string{"--- FAIL: BenchmarkParse/invalid-8", "parse_test.go:42: unexpected EOF"},
		},
		{
			name:    "panic",
			failure: "panic: runtime error: index out of range [4] with length 4\n\ngoroutine 7 [running]:\nexample.com/mod/parse.next(...)\n",
			want:    []string{"panic: runtime error: index out of range [4]", "example.com/mod/parse.next(...)"},
		},
		{
			name:    "fatal error",
			failure: "fatal error: all goroutines are asleep - deadlock!\n",
			want:    []string{"fatal error: all goroutines are asleep"},
		},
		{
			name:    "failed package",
			failure: "FAIL\texample.com/mod/parse\t0.512s\n",
			want:    []string{"FAIL\texample.com/mod/parse"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runFailing(t, header+tt.failure+passing+"FAIL\n")
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("error lacks %q:\n%s", want, got)
				}
			}
			if strings.Contains(got, "size-059") {
				t.Errorf("error includes output far from the failure:\n%s", got)
			}
		})
	}
}

func TestFailureOutputBlocks(t *testing.T) {
	lines := strings.SplitAfter(passingLines(40), "\n")
	passing := func(from, to int) string { return strings.Join(lines[from:to], "") }

	// The second marker falls within the first block and extends it. The third
	// starts a block of its own.
	out := passing(0, 5) + "--- FAIL: A\n" + passing(5, 8) + "--- FAIL: B\n" + passing(8, 25) + "--- FAIL: C\n" + passing(25, 26)
	want := "--- FAIL: A\n" + passing(5, 8) + "--- FAIL: B\n" + passing(8, 18) + "...\n--- FAIL: C\n" + passing(25, 26)
	if got := failureOutput([]byte(out)); got != strings.TrimSpace(want) {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestFailureOutputIsCapped(t *testing.T) {
	got := failureOutput([]byte(strings.Repeat("--- FAIL: BenchmarkParse\n", 500)))
	if len(got) > maxErrorOutput+len("...") {
		t.Errorf("got %d bytes, want at most about %d", len(got), maxErrorOutput)
	}
	if !strings.HasPrefix(got, "--- FAIL: BenchmarkParse\n") {
		t.Errorf("first failure was cut: %.60q", got)
	}
}

func TestRunErrorFallsBackToTail(t *testing.T) {
	got := runFailing(t, "first line\n"+passingLines(60)+"exit requested by TestMain\n")
	if !strings.HasSuffix(got, "exit requested by TestMain") {
		t.Errorf("error does not end with the last line:\n%s", got)
	}
	if strings.Contains(got, "first line") {
		t.Errorf("output was not truncated:\n%s", got)
	}
}
