package logger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	golog "github.com/op/go-logging"
)

func TestInitLoggerFileFiltersBelowConfiguredLevel(t *testing.T) {
	cases := []struct {
		name  string
		level golog.Level
		want  string
	}{
		{
			name:  "error",
			level: golog.ERROR,
			want:  "ERROR - error plain\nERROR - error formatted\nCRITICAL - critical plain",
		},
		{
			name:  "warning",
			level: golog.WARNING,
			want:  "WARNING - warning plain\nWARNING - warning formatted\nERROR - error plain\nERROR - error formatted\nCRITICAL - critical plain",
		},
		{
			name:  "notice",
			level: golog.NOTICE,
			want:  "NOTICE - notice plain\nNOTICE - notice formatted\nWARNING - warning plain\nWARNING - warning formatted\nERROR - error plain\nERROR - error formatted\nCRITICAL - critical plain",
		},
		{
			name:  "info",
			level: golog.INFO,
			want:  "INFO - info plain\nINFO - info formatted\nNOTICE - notice plain\nNOTICE - notice formatted\nWARNING - warning plain\nWARNING - warning formatted\nERROR - error plain\nERROR - error formatted\nCRITICAL - critical plain",
		},
		{
			name:  "debug",
			level: golog.DEBUG,
			want:  "DEBUG - debug plain\nDEBUG - debug formatted\nINFO - info plain\nINFO - info formatted\nNOTICE - notice plain\nNOTICE - notice formatted\nWARNING - warning plain\nWARNING - warning formatted\nERROR - error plain\nERROR - error formatted\nCRITICAL - critical plain",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logDir := t.TempDir()
			t.Setenv("XUI_LOG_FOLDER", logDir)
			t.Cleanup(CloseLogger)
			InitLogger(tc.level)

			Debug("debug plain")
			Debugf("debug %s", "formatted")
			Info("info plain")
			Infof("info %s", "formatted")
			Notice("notice plain")
			Noticef("notice %s", "formatted")
			Warning("warning plain")
			Warningf("warning %s", "formatted")

			logPath := filepath.Join(logDir, "3xui.log")
			if tc.level == golog.ERROR {
				if _, err := os.Stat(logPath); !os.IsNotExist(err) {
					t.Errorf("below-error logging created a file: stat error = %v, want not-exist", err)
				}
			}

			Error("error plain")
			Errorf("error %s", "formatted")
			logger.Load().Critical("critical plain")
			CloseLogger()

			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("read emitted file logs: %v", err)
			}
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			for i, line := range lines {
				if len(line) <= len(timeFormat) || line[len(timeFormat)] != ' ' {
					t.Fatalf("malformed file log line %q", line)
				}
				if _, err := time.Parse(timeFormat, line[:len(timeFormat)]); err != nil {
					t.Fatalf("invalid timestamp in file log line %q: %v", line, err)
				}
				lines[i] = line[len(timeFormat)+1:]
			}
			if got := strings.Join(lines, "\n"); got != tc.want {
				t.Errorf("file log messages =\n%s\nwant exactly:\n%s", got, tc.want)
			}
		})
	}
}
