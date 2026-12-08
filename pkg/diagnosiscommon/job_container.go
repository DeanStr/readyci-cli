package diagnosiscommon

import "strings"

// JobContainerFailure recognizes a runner diagnostic in observed output.
// Job containers and services share exit code 76.
func JobContainerFailure(observed string, exitCode *int) string {
	if exitCode == nil || *exitCode != 76 {
		return ""
	}
	for line := range strings.SplitSeq(observed, "\n") {
		detail, ok := strings.CutPrefix(line, "readyci job container: ")
		if !ok {
			continue
		}
		if strings.HasPrefix(detail, "image unavailable: ") || strings.HasPrefix(detail, "image volume shadows a runner mount at ") ||
			strings.HasPrefix(detail, "the image could not record its environment; ") {
			return line
		}
		switch detail {
		case "image pull failed", "start failed", "teardown failed", "failed to stage command inputs or state", "could not retain the image in the cache lane", "loopback setup failed",
			"could not record the pending image pull", "could not recover the pending image pull", "could not clear the pending image pull",
			"Docker storage inspection failed", "image preparation requires persistent Docker storage; increase the cache lane size",
			"the persistent Docker store is unavailable; check the cache lane capacity",
			"insufficient free space to retain the image; increase the cache lane size":
			return line
		}
	}
	return ""
}
