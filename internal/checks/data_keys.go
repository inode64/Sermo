package checks

import "sermo/internal/conn"

// Result data-map keys shared by check implementations and consumers. These
// names are part of the event/web surface that Result.Data exposes.
const (
	DataKeyAllocated      = "allocated"
	DataKeyAge            = "age"
	DataKeyAddresses      = "addresses"
	DataKeyAttached       = "attached"
	DataKeyAvailablePct   = fieldAvailablePct
	DataKeyArrays         = fieldArrays
	DataKeyArray          = CheckKeyArray
	DataKeyAvailableBytes = fieldAvailableBytes
	DataKeyBackend        = CheckKeyBackend
	DataKeyBaselineCount  = "baseline_count"
	// DataKeyBusyReason marks a busy verdict's evidence (conn.Busy.Evidence);
	// its presence is what restores Busy from a snapshot.
	DataKeyBusyReason               = conn.ExtraKeyBusyReason
	DataKeyBytesRead                = "bytes_read"
	DataKeyFiles                    = "files"
	DataKeyRegex                    = CheckKeyRegex
	DataKeyTruncated                = "truncated"
	DataKeyBaselineBytes            = "baseline_bytes"
	DataKeyCapacityBytes            = "capacity_bytes"
	DataKeyChanged                  = "changed"
	DataKeyChip                     = CheckKeyChip
	DataKeyClockFailure             = "clock_failure"
	DataKeyCount                    = CheckKeyCount
	DataKeyConnectedClients         = conn.ExtraKeyConnectedClients
	DataKeyCurrentBytes             = "current_bytes"
	DataKeyDaysLeft                 = "days_left"
	DataKeyDBusActivatable          = conn.ExtraKeyDBusActivatable
	DataKeyDBusAddress              = conn.ExtraKeyDBusAddress
	DataKeyDBusBusID                = conn.ExtraKeyDBusBusID
	DataKeyDBusBusName              = conn.ExtraKeyDBusBusName
	DataKeyDBusInterface            = conn.ExtraKeyDBusInterface
	DataKeyDBusObjectPath           = conn.ExtraKeyDBusObjectPath
	DataKeyDBusOwner                = conn.ExtraKeyDBusOwner
	DataKeyDBusProbe                = conn.ExtraKeyDBusProbe
	DataKeyDBusProperty             = conn.ExtraKeyDBusProperty
	DataKeyDBusPropertyValue        = conn.ExtraKeyDBusPropertyValue
	DataKeyDBusUniqueName           = conn.ExtraKeyDBusUniqueName
	DataKeyDegraded                 = fieldDegraded
	DataKeyDetached                 = "detached"
	DataKeyDegradedArrays           = "degraded_arrays"
	DataKeyBus                      = "bus"
	DataKeyBusPort                  = "bus_port"
	DataKeyConnected                = "connected"
	DataKeyDevice                   = CheckKeyDevice
	DataKeyDNSNames                 = "dns_names"
	DataKeyDatabase                 = CheckKeyDatabase
	DataKeyEngine                   = CheckKeyEngine
	DataKeyIOStopped                = "io_stopped"
	DataKeySQLStopped               = "sql_stopped"
	DataKeyBehindSeconds            = "behind_seconds"
	DataKeyPendingBytes             = CheckKeyPendingBytes
	DataKeyUnreceivedBytes          = "unreceived_bytes"
	DataKeyUnappliedBytes           = "unapplied_bytes"
	DataKeyPendingError             = "pending_error"
	DataKeySourceHost               = "source_host"
	DataKeyLastIOError              = "last_io_error"
	DataKeyLastSQLError             = "last_sql_error"
	DataKeyConnections              = "connections"
	DataKeyFamily                   = "family"
	DataKeyFirmware                 = "firmware"
	DataKeyFingerprint              = "fingerprint"
	DataKeyFingerprintOld           = "fingerprint_old"
	DataKeyFrequencyPPM             = "frequency_ppm"
	DataKeyFreeBytes                = fieldFreeBytes
	DataKeyFreePct                  = fieldFreePct
	DataKeyFSType                   = CheckKeyFSType
	DataKeyGateway                  = "gateway"
	DataKeyGlusterBricksExpected    = "gluster_bricks_expected"
	DataKeyGlusterBricksOnline      = "gluster_bricks_online"
	DataKeyGlusterHealEntries       = "gluster_heal_entries"
	DataKeyGlusterIssues            = "gluster_issues"
	DataKeyGlusterPeersConnected    = "gluster_peers_connected"
	DataKeyGlusterPeersDisconnected = "gluster_peers_disconnected"
	DataKeyGlusterPeersExpected     = "gluster_peers_expected"
	DataKeyGlusterSelfHealOnline    = "gluster_self_heal_online"
	DataKeyGlusterSelfHealTotal     = "gluster_self_heal_total"
	DataKeyGlusterSplitBrainEntries = "gluster_split_brain_entries"
	DataKeyGlusterVolumesExpected   = "gluster_volumes_expected"
	DataKeyGlusterVolumesStarted    = "gluster_volumes_started"
	DataKeyGrowthBytes              = "growth_bytes"
	// DataKeyIncreaseSuffix follows a max_increase field in result data (a
	// connection check's probe field, or a command check's JSON path as
	// written): the field's rise within its window.
	DataKeyIncreaseSuffix     = "_increase"
	DataKeyGrowthCount        = "growth_count"
	DataKeyHealth             = "health"
	DataKeyHost               = fieldHost
	DataKeyInodesTotal        = "inodes_total"
	DataKeyInodesFree         = fieldInodesFree
	DataKeyInodesFreePct      = fieldInodesFreePct
	DataKeyInodesUsedPct      = fieldInodesUsedPct
	DataKeyInputs             = "inputs"
	DataKeyInterface          = CheckKeyInterface
	DataKeyInterfaces         = "interfaces"
	DataKeyIssuer             = "issuer"
	DataKeyKeyBits            = "key_bits"
	DataKeyKills              = "kills"
	DataKeyKind               = "kind"
	DataKeyCarrierChanges     = "carrier_changes"
	DataKeyDriver             = "driver"
	DataKeyDumps              = "dumps"
	DataKeyDuplex             = "duplex"
	DataKeyMAC                = "mac"
	DataKeyMTU                = "mtu"
	DataKeyLabel              = CheckKeyLabel
	DataKeyLanguage           = CheckKeyLanguage
	DataKeyLastOffsetSeconds  = "last_offset_seconds"
	DataKeyLatencyMS          = "latency_ms"
	DataKeyLeap               = "leap"
	DataKeyLoad1              = fieldLoad1
	DataKeyLVMReasons         = "lvm_reasons"
	DataKeyLogicalVolume      = CheckKeyLogicalVolume
	DataKeyVolumeGroup        = CheckKeyVolumeGroup
	DataKeyLVMFreeBytes       = "vg_free_bytes"
	DataKeyLVMFreePct         = "free_pct"
	DataKeyLVMSizeBytes       = "vg_size_bytes"
	DataKeyLVMThinDataPct     = "thin_data_pct"
	DataKeyLVMThinMetadataPct = "thin_metadata_pct"
	DataKeyLVMTransition      = "lvm_transition"
	DataKeyLVMUsedBytes       = "vg_used_bytes"
	DataKeyLoad5              = fieldLoad5
	DataKeyLoad15             = fieldLoad15
	DataKeyMax                = "max"
	DataKeyMaxBytes           = "max_bytes"
	DataKeyMetric             = fieldMetric
	DataKeyMinRules           = CheckKeyMinRules
	DataKeyMode               = "mode"
	DataKeyModel              = "model"
	DataKeyMountSampleError   = "mount_sample_error"
	DataKeyMountFailure       = "mount_failure"
	DataKeyModifiedAt         = "modified_at"
	DataKeyMounted            = CheckKeyMounted
	DataKeyMounts             = "mounts"
	DataKeyMountPoint         = "mount_point"
	DataKeyNew                = fieldNew
	DataKeyNumCPU             = "num_cpu"
	DataKeyNotAfter           = "not_after"
	DataKeyNotBefore          = "not_before"
	DataKeyOf                 = CheckKeyOf
	DataKeyOffsetAbsSeconds   = "offset_abs_seconds"
	DataKeyOffsetSeconds      = "offset_seconds"
	DataKeyOld                = fieldOld
	DataKeyOldestIdleSeconds  = "oldest_idle_seconds"
	DataKeyOp                 = CheckKeyOp
	DataKeyOptions            = CheckKeyOptions
	DataKeyOrg                = CheckKeyOrg
	DataKeyPages              = "pages"
	DataKeyPerCPU             = CheckKeyPerCPU
	// DataKeyOutput carries bounded command/app stdout/stderr for event threading.
	DataKeyOutput             = "output"
	DataKeyPath               = CheckKeyPath
	DataKeyPaths              = "paths"
	DataKeyPackageDB          = "package_db"
	DataKeyPID                = "pid"
	DataKeyPIDs               = "pids"
	DataKeyProcesses          = "processes"
	DataKeyLibraries          = "libraries"
	DataKeyMissingLibrary     = "missing_library"
	DataKeyDependencies       = "dependencies"
	DataKeyActionBlocked      = "action_blocked"
	DataKeyPort               = fieldPort
	DataKeyPowerCycles        = "power_cycles"
	DataKeyPresent            = "present"
	DataKeyProtectedCount     = "protected_count"
	DataKeyProgressPct        = "progress_pct"
	DataKeyPrecisionSeconds   = "precision_seconds"
	DataKeyProtocol           = "protocol"
	DataKeyPublicKeyAlgorithm = "public_key_algorithm"
	DataKeyQuery              = CheckKeyQuery
	DataKeyRecursive          = CheckKeyRecursive
	DataKeyRecovering         = fieldRecovering
	DataKeyRaidMembers        = "raid_members"
	DataKeyRaidMismatchCount  = "raid_mismatch_cnt"
	DataKeyRaidOperation      = "raid_operation"
	DataKeyRaidProgressPct    = "raid_progress_pct"
	DataKeyRaidTransitions    = "raid_transitions"
	DataKeyReferenceAddress   = "reference_address"
	DataKeyReferenceAgeSecs   = "reference_age_seconds"
	DataKeyReferenceID        = "reference_id"
	DataKeyReferenceTime      = "reference_time"
	DataKeyReplacedBinaries   = "replaced_binaries"
	// DataKeyReplacedAt is when the file a process still runs or maps was
	// replaced on disk (RFC 3339), absent when unknown.
	DataKeyReplacedAt = "replaced_at"
	// DataKeyReplacedScope says what a stale_binary finding affects, one of the
	// StaleScope* values.
	DataKeyReplacedScope      = "replaced_scope"
	DataKeyResidualFreqPPM    = "residual_frequency_ppm"
	DataKeyResult             = CheckKeyResult
	DataKeyResource           = CheckKeyResource
	DataKeyRMSOffsetSeconds   = "rms_offset_seconds"
	DataKeyRootDelayMS        = "root_delay_ms"
	DataKeyRootDispersionMS   = "root_dispersion_ms"
	DataKeyRotationRate       = "rotation_rate"
	DataKeyRoutes             = "routes"
	DataKeyRules              = CheckKeyRules
	DataKeySampleError        = "sample_error"
	DataKeyServer             = "server"
	DataKeyTerminalSessions   = "terminal_sessions"
	DataKeySMBSessions        = "smb_sessions"
	DataKeySelfTest           = "self_test"
	DataKeySerialNumber       = CheckKeySerialNumber
	DataKeySignatureAlgorithm = "signature_algorithm"
	DataKeySize               = CheckKeySize
	DataKeyScope              = CheckKeyScope
	DataKeySkewPPM            = "skew_ppm"
	DataKeySocket             = conn.ExtraKeySocket
	DataKeySource             = CheckKeySource
	DataKeySources            = "sources"
	DataKeySourcesOnline      = "sources_online"
	DataKeySourcesOffline     = "sources_offline"
	DataKeySourcesUnresolved  = "sources_unresolved"
	DataKeyStatus             = "status"
	DataKeyStratum            = "stratum"
	DataKeySubject            = "subject"
	// DataKeySummary is an optional compact rendering of a successful result.
	// Message retains the full diagnostic; configured summaries override this hint.
	DataKeySummary            = CheckKeySummary
	DataKeySubprotocol        = CheckKeySubprotocol
	DataKeySynchronized       = "synchronized"
	DataKeyThreshold          = CheckKeyThreshold
	DataKeyTrigger            = "trigger"
	DataKeyTotal              = fieldTotal
	DataKeyTotalBytes         = fieldTotalBytes
	DataKeyType               = CheckKeyType
	DataKeyScanned            = "scanned"
	DataKeyUnit               = "unit"
	DataKeyUnitAttribution    = "unit_attribution"
	DataKeyUnits              = "units"
	DataKeyUnreadable         = "unreadable"
	DataKeyUsers              = "users"
	DataKeySessions           = "sessions"
	DataKeyDimension          = "dimension"
	DataKeyHolders            = "holders"
	DataKeyInstances          = fieldInstances
	DataKeyInstancesMax       = "instances_max"
	DataKeyInstancesUID       = "instances_uid"
	DataKeyWatches            = fieldWatches
	DataKeyWatchesMax         = "watches_max"
	DataKeyWatchesUID         = "watches_uid"
	DataKeyUpdateIntervalSecs = "update_interval_seconds"
	DataKeyUsedBytes          = fieldUsedBytes
	DataKeyUsedPct            = fieldUsedPct
	DataKeyValue              = fieldValue
	DataKeyVersion            = "version"
	DataKeyVersionOld         = "version_old"
	DataKeyVersionShort       = "version_short"
	DataKeyViolationCount     = "violation_count"
	DataKeyViolations         = "violations"
	DataKeyWWN                = "wwn"
	DataKeyWindow             = "window"
	DataKeyNumberFiles        = "number_files"
	DataKeyZombies            = "zombies"
)

// Hardware-RAID result keys are kept together because StorCLI and SSA CLI
// publish the same controller-health model.
const (
	DataKeyHardwareRAIDControllers         = "raid_controllers"
	DataKeyHardwareRAIDVolumes             = "raid_volumes"
	DataKeyHardwareRAIDDrives              = "raid_drives"
	DataKeyHardwareRAIDEnclosures          = "raid_enclosures"
	DataKeyHardwareRAIDCaches              = "raid_caches"
	DataKeyHardwareRAIDBatteries           = "raid_batteries"
	DataKeyHardwareRAIDMediaErrors         = "raid_media_errors"
	DataKeyHardwareRAIDOtherErrors         = "raid_other_errors"
	DataKeyHardwareRAIDPredictiveFailures  = "raid_predictive_failures"
	DataKeyHardwareRAIDSMARTAlerts         = "raid_smart_alerts"
	DataKeyHardwareRAIDCorrectableErrors   = "raid_correctable_errors"
	DataKeyHardwareRAIDUncorrectableErrors = "raid_uncorrectable_errors"
	DataKeyHardwareRAIDIssues              = "raid_issues"
	DataKeyHardwareRAIDAdvisories          = "raid_advisories"
	DataKeyHardwareRAIDControllerDetails   = "raid_controller_details"
	DataKeyHardwareRAIDCacheDetails        = "raid_cache_details"
	DataKeyHardwareRAIDVolumeDetails       = "raid_volume_details"
	DataKeyHardwareRAIDDriveDetails        = "raid_drive_details"
)

// DataKeyDeviceState is an active, device-reported operation such as a SMART
// self-test or RAID/LVM recovery. It is distinct from check health.
const DataKeyDeviceState = "device_state"

// Pattern analyzer result data keys.
const (
	DataKeyPatternID       = "pattern_id"
	DataKeyPatternLine     = "pattern_line"
	DataKeyPatternSeverity = "pattern_severity"
)

// Result data-map source values.
const (
	DataSourceBackend = DataKeyBackend
)
