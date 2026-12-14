package reapi

import "testing"

// FuzzDecode checks that no bytes make a decoder panic: they come from
// whoever calls a server, and from a server to its clients and workers.
func FuzzDecode(f *testing.F) {
	f.Add([]byte(nil))
	f.Add((&Directory{Files: []FileNode{{Name: "a", Digest: DigestOf(nil), Executable: true}}}).Marshal())
	f.Add((&ActionResult{ExitCode: 1, OutputFiles: []OutputFile{{Path: "o", Digest: DigestOf(nil)}}}).Marshal())
	f.Add([]byte{0x0a, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f})
	f.Fuzz(func(t *testing.T, b []byte) {
		UnmarshalDigest(b)
		UnmarshalDirectory(b)
		UnmarshalPlatform(b)
		UnmarshalCommand(b)
		UnmarshalAction(b)
		UnmarshalActionResult(b)
		UnmarshalTree(b)
		UnmarshalExecute(b)
		UnmarshalReadRequest(b)
		UnmarshalReadResponse(b)
		UnmarshalWritten(b)
		UnmarshalName(b)
		UnmarshalBatchReadResponse(b)
		UnmarshalJob(b)
		UnmarshalOperation(b)
	})
}
