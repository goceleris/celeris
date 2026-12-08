//go:build linux && !lpcause

package epoll

// LPCAUSE diag (throwaway branches ab/job2diag-*, not for merge): the release
// build. lpDiag is a false constant, so every `if lpDiag { ... }` in loop.go is
// removed by the compiler before code generation and this build is
// instruction-identical to its base (cmp5 masked, linux arm64 and amd64). The
// counting build is lpcause_on.go (go build -tags lpcause).
const lpDiag = false

func lpcAccept(*Loop)                        {}
func lpcFlush(*Loop, uint64, uint64, uint64) {}
func lpcReport(*Loop)                        {}
func lpcBeforeWait(*Loop)                    {}
func lpcAfterWait(*Loop, int)                {}
func lpcH2Sample(*Loop)                      {}
