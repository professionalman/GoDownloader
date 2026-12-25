package aria2

import (
	"strings"

	"downloader/internal/job"
)

// mapAria2Status maps raw aria2 status strings to application job status.
func mapAria2Status(raw string) job.JobStatus {
	switch raw {
	case "active":
		return job.StatusDownloading
	case "waiting":
		return job.StatusQueued
	case "paused":
		return job.StatusPaused
	case "complete":
		return job.StatusCompleted
	case "error":
		return job.StatusFailed
	case "removed":
		return job.StatusCancelled
	default:
		return job.StatusFailed
	}
}

// aria2ErrorMessages maps aria2 error codes (aria2c manual, "EXIT STATUS"; tellStatus errorCode) to user-facing text.
var aria2ErrorMessages = map[string]string{
	"2":  "The connection timed out.",
	"3":  "The file was not found on the server (404).",
	"4":  "The file was not found on the server (repeated 404 responses).",
	"5":  "The download was stopped because the transfer speed was too slow.",
	"6":  "A network problem occurred.",
	"7":  "The download was interrupted because aria2 shut down.",
	"8":  "The server does not support resuming, so the partial download cannot be continued. Retry to start it again.",
	"9":  "Not enough disk space is available.",
	"10": "The partial download does not match the server file (piece length changed). Delete the job and add it again.",
	"11": "aria2 is already downloading the same file.",
	"13": "A file already exists at the download path.",
	"14": "The downloaded file could not be renamed.",
	"15": "An existing file could not be opened.",
	"16": "The download file could not be created.",
	"17": "A file read/write error occurred.",
	"18": "The download folder could not be created.",
	"19": "The server name could not be resolved (DNS).",
	"21": "An FTP command failed.",
	"22": "The server, or the proxy, sent a bad or unexpected HTTP response. If you use a proxy, check its user name and password.",
	"23": "Too many redirects.",
	"24": "The server rejected the request (HTTP authorization failed).",
	"28": "aria2 rejected a download option.",
	"29": "The server is temporarily overloaded or under maintenance (503). Retry later.",
	"32": "The checksum of the downloaded file does not match.",
}

// aria2Code1Hint explains the generic-code (1) messages users actually meet. aria2's own words stay in the text,
// so nothing is hidden; the explanation says what happened and what Retry does.
func aria2Code1Hint(detail string) string {
	switch strings.TrimSuffix(strings.TrimSpace(detail), ".") {
	case "No URI available":
		// Every connection attempt to the source failed and aria2 ran out of retries (observed: server stopped).
		return "The server could not be reached or stopped responding, and aria2 gave up after its retries " +
			"(aria2: No URI available). Retry continues from where the download stopped."
	}
	return ""
}

// normalizeError converts aria2 error codes and messages into user-friendly strings.
func normalizeError(code, message string) string {
	if code == "0" {
		return "" // no error
	}
	detail := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(message, "error "), "Error: "))
	if text, ok := aria2ErrorMessages[code]; ok {
		return text
	}
	if code == "1" {
		// "Unknown error" in aria2 covers many causes (aborted transfer, lost connection, control-file mismatch);
		// keep aria2's own message when it gives one so the cause is not hidden behind a generic text.
		if hint := aria2Code1Hint(detail); hint != "" {
			return hint
		}
		if detail != "" {
			return "aria2 stopped the download: " + detail
		}
		return "aria2 stopped the download for an unspecified reason. Retry, or check the aria2 log for details."
	}
	if detail != "" {
		return detail
	}
	if code != "" {
		return "Download failed with aria2 error code " + code + "."
	}
	return "An unknown download error occurred."
}
