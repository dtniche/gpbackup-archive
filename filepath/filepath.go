package filepath

/*
 * This file contains structs and functions used in both backup and restore
 * related to interacting with files and directories, both locally and
 * remotely over SSH.
 */

import (
	"fmt"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/greenplum-db/gp-common-go-libs/cluster"
	"github.com/greenplum-db/gp-common-go-libs/dbconn"
	"github.com/greenplum-db/gp-common-go-libs/gplog"
	"github.com/greenplum-db/gp-common-go-libs/operating"
)

type FilePathInfo struct {
	PID                    int
	SegDirMap              map[int]string
	Timestamp              string
	UserSpecifiedBackupDir string
	UserSpecifiedSegPrefix string
	BaseDataDir            string
	UserSpecifiedReportDir string
	SingleBackupDir        bool
}

func NewFilePathInfo(c *cluster.Cluster, userSpecifiedBackupDir string, timestamp string, userSegPrefix string, singleBackupDir bool, useMirrors ...bool) FilePathInfo {
	backupFPInfo := FilePathInfo{}
	backupFPInfo.PID = os.Getpid()
	backupFPInfo.UserSpecifiedBackupDir = userSpecifiedBackupDir
	// We only need the segment prefix to support restoring the legacy backup file format.
	// New backups should not set it, and the existence of a segment prefix can be used
	// as a proxy to determine whether a backup set is in the old or new format.
	backupFPInfo.UserSpecifiedSegPrefix = userSegPrefix
	backupFPInfo.UserSpecifiedReportDir = ""
	backupFPInfo.Timestamp = timestamp
	backupFPInfo.SegDirMap = make(map[int]string)
	backupFPInfo.BaseDataDir = "<SEG_DATA_DIR>"
	backupFPInfo.SingleBackupDir = singleBackupDir

	// While gpbackup doesn't care about mirrors, gpbackup_manager uses FilePathInfo and needs
	// to record mirror information for deleting backups, so we add that functionality here.
	role := "p"
	if len(useMirrors) == 1 && useMirrors[0] {
		role = "m"
	}
	for _, content := range c.ContentIDs {
		backupFPInfo.SegDirMap[content] = c.GetDirForContent(content, role)
	}

	return backupFPInfo
}

/*
 * Restoring a future-dated backup is allowed (e.g. the backup was taken in a
 * different time zone that is ahead of the restore time zone), so only check
 * format, not whether the timestamp is earlier than the current time.
 */
func IsValidTimestamp(timestamp string) bool {
	timestampFormat := regexp.MustCompile(`^([0-9]{14})$`)
	return timestampFormat.MatchString(timestamp)
}

func (backupFPInfo *FilePathInfo) IsUserSpecifiedBackupDir() bool {
	return backupFPInfo.UserSpecifiedBackupDir != ""
}

// Here we must differentiate between the "single-backup-dir" format and the default format, and
// return the correct location as appropriate
func (backupFPInfo *FilePathInfo) GetDirForContent(contentID int) string {
	baseDir := backupFPInfo.SegDirMap[contentID]
	if backupFPInfo.IsUserSpecifiedBackupDir() {
		baseDir = backupFPInfo.UserSpecifiedBackupDir
		if backupFPInfo.UserSpecifiedSegPrefix != "" || !backupFPInfo.SingleBackupDir {
			segDir := fmt.Sprintf("%s%d", backupFPInfo.UserSpecifiedSegPrefix, contentID)
			baseDir = path.Join(baseDir, segDir)
		}
	}
	return path.Join(baseDir, "backups", backupFPInfo.Timestamp[0:8], backupFPInfo.Timestamp)
}

func (backupFPInfo *FilePathInfo) GetReportDirectoryPath() string {
	if backupFPInfo.UserSpecifiedReportDir != "" {
		if !backupFPInfo.SingleBackupDir {
			segDir := fmt.Sprintf("%s%d", backupFPInfo.UserSpecifiedSegPrefix, -1)
			return path.Join(backupFPInfo.UserSpecifiedReportDir, segDir, "backups", backupFPInfo.Timestamp[0:8], backupFPInfo.Timestamp)
		}

		return backupFPInfo.UserSpecifiedReportDir
	}
	return backupFPInfo.GetDirForContent(-1)
}

func (backupFPInfo *FilePathInfo) replaceCopyFormatStringsInPath(templateFilePath string, contentID int) string {
	filePath := strings.Replace(templateFilePath, "<SEG_DATA_DIR>", backupFPInfo.SegDirMap[contentID], -1)
	return strings.Replace(filePath, "<SEGID>", strconv.Itoa(contentID), -1)
}

func (backupFPInfo *FilePathInfo) GetSegmentPipeFilePath(contentID int) string {
	templateFilePath := backupFPInfo.GetSegmentPipePathForCopyCommand()
	return backupFPInfo.replaceCopyFormatStringsInPath(templateFilePath, contentID)
}

func (backupFPInfo *FilePathInfo) GetSegmentPipePathForCopyCommand() string {
	return fmt.Sprintf("<SEG_DATA_DIR>/gpbackup_<SEGID>_%s_pipe_%d", backupFPInfo.Timestamp, backupFPInfo.PID)
}

func (backupFPInfo *FilePathInfo) GetTableBackupFilePath(contentID int, tableOid uint32, extension string, singleDataFile bool) string {
	templateFilePath := backupFPInfo.GetTableBackupFilePathForCopyCommand(tableOid, extension, singleDataFile)
	return backupFPInfo.replaceCopyFormatStringsInPath(templateFilePath, contentID)
}

func (backupFPInfo *FilePathInfo) GetTableBackupFilePathForCopyCommand(tableOid uint32, extension string, singleDataFile bool) string {
	backupFilePath := fmt.Sprintf("gpbackup_<SEGID>_%s", backupFPInfo.Timestamp)
	if !singleDataFile {
		backupFilePath += fmt.Sprintf("_%d", tableOid)
	}

	backupFilePath += extension

	// SeaboxSQL single-node mode: use coordinator directory (-1) for consistency with metadata
	if os.Getenv("SDB_COMPAT_MODE") == "seaboxsql" && backupFPInfo.IsUserSpecifiedBackupDir() {
		// Use GetDirForContent(-1) to get coordinator directory, which includes -1 prefix
		coordinatorDir := backupFPInfo.GetDirForContent(-1)
		// Replace <SEGID> with -1 for coordinator
		backupFilePath = strings.Replace(backupFilePath, "<SEGID>", "-1", 1)
		return path.Join(coordinatorDir, backupFilePath)
	}

	baseDir := backupFPInfo.BaseDataDir
	if backupFPInfo.IsUserSpecifiedBackupDir() {
		baseDir = backupFPInfo.UserSpecifiedBackupDir
		if backupFPInfo.UserSpecifiedSegPrefix != "" {
			baseDir = path.Join(baseDir, fmt.Sprintf("%s<SEGID>", backupFPInfo.UserSpecifiedSegPrefix))
		}
	}

	// SeaboxSQL with plugin but no user-specified backup dir
	// Construct full path with coordinator directory
	if os.Getenv("SDB_COMPAT_MODE") == "seaboxsql" && baseDir == "<SEG_DATA_DIR>" {
		// Use coordinator directory (content -1) for single-node mode
		coordinatorDir := backupFPInfo.SegDirMap[-1]
		if coordinatorDir == "" {
			coordinatorDir = backupFPInfo.GetDirForContent(-1)
		}
		// Replace <SEGID> with -1 for coordinator
		backupFilePath = strings.Replace(backupFilePath, "<SEGID>", "-1", 1)
		// Build full path: coordinatorDir/backups/YYYYMMDD/timestamp/filename
		fullPath := path.Join(coordinatorDir, "backups", backupFPInfo.Timestamp[0:8], backupFPInfo.Timestamp, backupFilePath)
		return fullPath
	}

	return path.Join(baseDir, "backups", backupFPInfo.Timestamp[0:8], backupFPInfo.Timestamp, backupFilePath)
}

var metadataFilenameMap = map[string]string{
	"config":                "config.yaml",
	"metadata":              "metadata.sql",
	"statistics":            "statistics.sql",
	"table of contents":     "toc.yaml",
	"report":                "report",
	"plugin_config":         "plugin_config.yaml",
	"error_tables_metadata": "error_tables_metadata",
	"error_tables_data":     "error_tables_data",
}

func (backupFPInfo *FilePathInfo) GetBackupFilePath(filetype string) string {
	return path.Join(backupFPInfo.GetDirForContent(-1), fmt.Sprintf("gpbackup_%s_%s", backupFPInfo.Timestamp, metadataFilenameMap[filetype]))
}

func (backupFPInfo *FilePathInfo) GetBackupHistoryFilePath() string {
	coordinatorDataDirectoryPath := backupFPInfo.SegDirMap[-1]
	return path.Join(coordinatorDataDirectoryPath, "gpbackup_history.yaml")
}

func (backupFPInfo *FilePathInfo) GetBackupHistoryDatabasePath() string {
	coordinatorDataDirectoryPath := backupFPInfo.SegDirMap[-1]
	return path.Join(coordinatorDataDirectoryPath, "gpbackup_history.db")
}

func (backupFPInfo *FilePathInfo) GetMetadataFilePath() string {
	return backupFPInfo.GetBackupFilePath("metadata")
}

func (backupFPInfo *FilePathInfo) GetStatisticsFilePath() string {
	return backupFPInfo.GetBackupFilePath("statistics")
}

func (backupFPInfo *FilePathInfo) GetTOCFilePath() string {
	return backupFPInfo.GetBackupFilePath("table of contents")
}

func (backupFPInfo *FilePathInfo) GetBackupReportFilePath() string {
	return backupFPInfo.GetBackupFilePath("report")
}

func (backupFPInfo *FilePathInfo) GetRestoreFilePath(restoreTimestamp string, filetype string) string {
	return path.Join(backupFPInfo.GetReportDirectoryPath(), fmt.Sprintf("gprestore_%s_%s_%s", backupFPInfo.Timestamp, restoreTimestamp, metadataFilenameMap[filetype]))
}

func (backupFPInfo *FilePathInfo) GetRestoreReportFilePath(restoreTimestamp string) string {
	return backupFPInfo.GetRestoreFilePath(restoreTimestamp, "report")
}

func (backupFPInfo *FilePathInfo) GetErrorTablesMetadataFilePath(restoreTimestamp string) string {
	return backupFPInfo.GetRestoreFilePath(restoreTimestamp, "error_tables_metadata")
}

func (backupFPInfo *FilePathInfo) GetErrorTablesDataFilePath(restoreTimestamp string) string {
	return backupFPInfo.GetRestoreFilePath(restoreTimestamp, "error_tables_data")
}

func (backupFPInfo *FilePathInfo) GetConfigFilePath() string {
	return backupFPInfo.GetBackupFilePath("config")
}

func (backupFPInfo *FilePathInfo) GetSegmentTOCFilePath(contentID int) string {
	return fmt.Sprintf("%s/gpbackup_%d_%s_toc.yaml", backupFPInfo.GetDirForContent(contentID), contentID, backupFPInfo.Timestamp)
}

func (backupFPInfo *FilePathInfo) GetPluginConfigPath() string {
	return backupFPInfo.GetBackupFilePath("plugin_config")
}

func (backupFPInfo *FilePathInfo) GetSegmentHelperFilePath(contentID int, suffix string) string {
	return path.Join(backupFPInfo.SegDirMap[contentID], fmt.Sprintf("gpbackup_%d_%s_%s_%d", contentID, backupFPInfo.Timestamp, suffix, backupFPInfo.PID))
}

func (backupFPInfo *FilePathInfo) GetHelperLogPath() string {
	currentUser, _ := operating.System.CurrentUser()
	homeDir := currentUser.HomeDir
	return fmt.Sprintf("%s/gpAdminLogs/gpbackup_helper_%s.log", homeDir, backupFPInfo.Timestamp[0:8])
}

/*
 * Helper functions
 */

func ParseSegPrefix(backupDir string, timestamp string) (string, bool, error) {
	if backupDir == "" || timestamp == "" {
		return "", false, nil
	}

	dateString := timestamp[:8]
	_, err := operating.System.Stat(fmt.Sprintf("%s/backups/%s/%s", backupDir, dateString, timestamp))
	if err == nil {
		// We're using the single-backup-dir directory format, there's no prefix to parse
		return "", true, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return "", false, fmt.Errorf("Failure while trying to locate backup directory in %s. Error: %s", backupDir, err.Error())
	}

	// We're using the legacy directory format, try to find a prefix
	backupDirForCoordinator, err := operating.System.Glob(fmt.Sprintf("%s/*-1/backups", backupDir))
	if err != nil {
		return "", false, fmt.Errorf("Failure while trying to locate backup directory in %s. Error: %s", backupDir, err.Error())
	}
	if len(backupDirForCoordinator) == 0 {
		return "", false, fmt.Errorf("Backup directory in %s missing", backupDir)
	}
	if len(backupDirForCoordinator) != 1 {
		return "", false, fmt.Errorf("Multiple backup directories in %s", backupDir)
	}
	indexOfBackupsSubstr := strings.LastIndex(backupDirForCoordinator[0], "-1/backups")
	_, segPrefix := path.Split(backupDirForCoordinator[0][:indexOfBackupsSubstr])

	return segPrefix, false, nil
}

func GetTimestampFromBackupDirectory(backupDir string) (string, error) {
	if backupDir == "" {
		return "", fmt.Errorf("No backup directory provided, please specify a timestamp using the --timestamp flag")
	}

	var timestampDirs []string
	_, err := operating.System.Stat(fmt.Sprintf("%s/backups", backupDir))
	if err == nil {
		timestampDirs, err = operating.System.Glob(fmt.Sprintf("%s/backups/*/*", backupDir))
	} else if os.IsNotExist(err) {
		timestampDirs, err = operating.System.Glob(fmt.Sprintf("%s/*-1/backups/*/*", backupDir))
	}

	if err != nil {
		return "", fmt.Errorf("Failure while trying to determine timestamp from backup directory %s. Error: %s", backupDir, err.Error())
	}

	if len(timestampDirs) == 0 {
		return "", fmt.Errorf("No timestamp directories found under %s", backupDir)
	}
	if len(timestampDirs) != 1 {
		return "", fmt.Errorf("Multiple timestamp directories found under %s, please specify a timestamp using the --timestamp flag", backupDir)
	}

	timestamp := path.Base(string(timestampDirs[0]))
	return timestamp, nil
}

func GetSegPrefix(connectionPool *dbconn.DBConn) string {
	// Skip in SeaboxSQL compatibility mode - no pg_filespace_entry or gp_segment_configuration
	if os.Getenv("SDB_COMPAT_MODE") == "seaboxsql" {
		return ""
	}
	query := ""
	if connectionPool.Version.Before("6") {
		query = "SELECT fselocation FROM pg_filespace_entry WHERE fsedbid = 1;"
	} else {
		query = "SELECT datadir FROM gp_segment_configuration WHERE content = -1 AND role = 'p';"
	}
	result := ""
	err := connectionPool.Get(&result, query)
	gplog.FatalOnError(err)
	_, segPrefix := path.Split(result)
	segPrefix = segPrefix[:len(segPrefix)-2] // Remove "-1" segment ID from string
	return segPrefix
}
