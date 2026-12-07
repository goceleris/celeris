//go:build linux && !lpcause

package epoll

// LPCAUSE diag (throwaway branch ab/lpcause-20612b71, not for merge): the
// release build. lpDiag is a false constant, so every `if lpDiag { ... }` in
// loop.go is removed by the compiler before code generation and this build is
// instruction-identical to 20612b71 (cmp5 masked, linux arm64 and amd64). The
// counting build is lpcause_on.go (go build -tags lpcause).
const lpDiag = false

func lpcAccept(*Loop)                        {}
func lpcFlush(*Loop, uint64, uint64, uint64) {}
func lpcReport(*Loop)                        {}
