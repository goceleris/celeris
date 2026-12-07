# Prints the COMPLETE output of every failing run of the stressed test (from its '=== RUN' line to its '--- FAIL' summary and the
# indented lines under it: message and goroutine dump included), and every race or panic with 120 lines after it. Throwaway branch only.
import sys
lines = open(sys.argv[1], errors="replace").read().split("\n")
top = "TestDirectCancelWatchCallbackInFlightAcrossTheStatementsEnd"
start = None
for i, l in enumerate(lines):
    if l == "=== RUN   " + top:
        start = i
    if l.startswith("--- FAIL: " + top + " ") and start is not None:
        end = i
        while end + 1 < len(lines) and lines[end + 1].startswith("    "):
            end += 1
        print("----- failing run: log lines %d to %d -----" % (start + 1, end + 1))
        print("\n".join(lines[start:end + 1]))
for i, l in enumerate(lines):
    if "WARNING: DATA RACE" in l or l.startswith("panic:"):
        print("----- race or panic at log line %d -----" % (i + 1))
        print("\n".join(lines[max(0, i - 5):i + 120]))
