package cli

// Kept as consts: a typo between flag registration and read-back would silently
// return the zero value.
const (
	flagConfig         = "config"
	flagConfigShort    = "c"
	flagConfirmCluster = "confirm-cluster"
	flagCount          = "count"
	flagCPU            = "cpu"
	flagDisk           = "disk"
	flagDryRun         = "dry-run"
	flagLogFile        = "log-file"
	flagLogFormat      = "log-format"
	flagLogLevel       = "log-level"
	flagMemoryMiB      = "memory-mib"
	flagNoColor        = "no-color"
	flagNoMotion       = "no-motion"
	flagOutput         = "output"
	flagOutputFile     = "output-file"
	flagOutputShort    = "o"
	flagPrune          = "prune"
	flagQuiet          = "quiet"
	flagVerbose        = "verbose"
	flagYes            = "yes"
	flagYesShort       = "y"
)

// Kept as consts: a typo between cobra registration and the policy tables would
// silently drop a command.
const (
	cmdNameApply   = "apply"
	cmdNameDestroy = "destroy"
	cmdNameInit    = "init"
	cmdNameList    = "list"
	cmdNameNode    = "node"
	cmdNameStatus  = "status"
	cmdNameUp      = "up"
)
