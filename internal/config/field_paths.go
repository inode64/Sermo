package config

import (
	"fmt"

	"sermo/internal/process"
	"sermo/internal/rules"
)

const (
	enginePathBackend             = SectionEngine + "." + EngineKeyBackend
	enginePathDiagnostics         = SectionEngine + "." + EngineKeyDiagnostics
	enginePathDiagnosticsInterval = SectionEngine + "." + EngineKeyDiagnosticsInterval
	enginePathMaxParallelChecks   = SectionEngine + "." + EngineKeyMaxParallelChecks
	enginePathRuntime             = SectionEngine + "." + EngineKeyRuntime
	enginePathStartupDelay        = SectionEngine + "." + EngineKeyStartupDelay
	enginePathStateCacheSize      = SectionEngine + "." + EngineKeyStateCacheSize
	enginePathUserLookup          = SectionEngine + "." + EngineKeyUserLookup
	enginePathUserLookupTimeout   = SectionEngine + "." + EngineKeyUserLookupTimeout

	pathsPathLocks = SectionPaths + "." + pathKeyLocks

	webPathAddress           = SectionWeb + "." + WebKeyAddress
	webPathAllowedHosts      = SectionWeb + "." + WebKeyAllowedHosts
	webPathGuest             = SectionWeb + "." + WebKeyGuest
	webPathGuestPasswordFile = SectionWeb + "." + WebKeyGuestPasswordFile
	webPathPasswordFile      = SectionWeb + "." + WebKeyPasswordFile
	webPathPort              = SectionWeb + "." + WebKeyPort
	webPathPublicURL         = SectionWeb + "." + WebKeyPublicURL
	webPathSessionTTL        = SectionWeb + "." + WebKeySessionTTL
	webPathLoginMessage      = SectionWeb + "." + WebKeyLoginMessage
	webPathTrustedProxy      = SectionWeb + "." + WebKeyTrustedProxy

	policyPathBackoff          = sectionPolicy + "." + rules.PolicyKeyBackoff
	policyPathBackoffFactor    = policyPathBackoff + "." + rules.BackoffKeyFactor
	policyPathBackoffInitial   = policyPathBackoff + "." + rules.BackoffKeyInitial
	policyPathBackoffMax       = policyPathBackoff + "." + rules.BackoffKeyMax
	policyPathCooldown         = sectionPolicy + "." + rules.PolicyKeyCooldown
	policyPathMaxActions       = sectionPolicy + "." + rules.PolicyKeyMaxActions
	policyPathMaxActionsWindow = sectionPolicy + "." + rules.PolicyKeyMaxActionsWindow
	defaultsPathPolicyCooldown = sectionDefaults + "." + policyPathCooldown
	defaultsPathVariables      = sectionDefaults + "." + sectionVariables

	versionsPathCurrentFrom = keyVersions + "." + keyVersionsCurrentFrom
	versionsPathFrom        = keyVersions + "." + keyVersionsFrom
	versionsPathRequire     = keyVersions + "." + keyVersionsRequire
	versionsPathSuffix      = keyVersions + "." + keyVersionsSuffix
	versionsPathUnversioned = keyVersions + "." + keyVersionsUnversioned

	mountPath           = StorageKeyMount
	mountPathRefcount   = mountPath + "." + MountKeyRefcount
	mountPathStopPolicy = mountPath + "." + process.SectionStopPolicy
	mountPathUmount     = mountPath + "." + MountKeyUmount

	controlPathType = SectionControl + "." + keyType

	reloadPathCommand = SectionReload + "." + ReloadKeyCommand
	reloadPathSignal  = SectionReload + "." + ReloadKeySignal
	reloadPathWhen    = SectionReload + "." + ReloadKeyWhen

	stopPolicyPathCleanOnStop = process.SectionStopPolicy + "." + keyCleanOnStop
	stopPolicyPathFilesAbsent = process.SectionStopPolicy + "." + keyFilesAbsent
)

func engineFieldPath(field string) string {
	return SectionEngine + "." + field
}

func pathsFieldPath(field string) string {
	return SectionPaths + "." + field
}

func defaultsFieldPath(field string) string {
	return sectionDefaults + "." + field
}

func defaultsVariablePath(name string) string {
	return defaultsPathVariables + "." + name
}

func securityFieldPath(field string) string {
	return sectionSecurity + "." + field
}

func mountUmountFieldPath(field string) string {
	return mountPathUmount + "." + field
}

func notifierPath(name string) string {
	return pathKeyNotifiers + "." + name
}

func notifierFieldPath(name, field string) string {
	return notifierPath(name) + "." + field
}

func variablePath(name string) string {
	return SectionVariables + "." + name
}

func variableFieldPath(name, field string) string {
	return variablePath(name) + "." + field
}

func processEntryPath(name string) string {
	return process.SectionProcesses + "." + name
}

func processFieldPath(name, field string) string {
	return processEntryPath(name) + "." + field
}

func pidfilesRolePath(role string) string {
	return process.ServiceKeyPidfiles + "." + role
}

func serviceBackendPath(backend string) string {
	return ServiceKeyService + "." + backend
}

func alsoServiceBackendPath(backend string) string {
	return ServiceKeyAlsoService + "." + backend
}

func serviceMonitorFieldPath(monitor, field string) string {
	return monitor + "." + field
}

func serviceMonitorOnChangePath(monitor string) string {
	return serviceMonitorFieldPath(monitor, ServiceMonitorKeyOnChange)
}

func serviceMonitorOnChangeFieldPath(monitor, field string) string {
	return serviceMonitorOnChangePath(monitor) + "." + field
}

func stopPolicyCleanOnStopEntryPath(i int) string {
	return fmt.Sprintf(validationListIndexFormat, stopPolicyPathCleanOnStop, i)
}

func watchPath(name string) string {
	return SectionWatches + "." + name
}

func watchFieldPath(name, field string) string {
	return watchPath(name) + "." + field
}

func watchCheckPath(name string) string {
	return watchFieldPath(name, WatchKeyCheck)
}

func watchCheckFieldPath(name, field string) string {
	return watchCheckPath(name) + "." + field
}

func watchMetricsPath(name string) string {
	return watchFieldPath(name, sectionMetrics)
}

func watchMetricPath(name, metric string) string {
	return watchMetricsPath(name) + "." + metric
}

func thenFieldPath(prefix, field string) string {
	return prefix + "." + rules.RuleFieldThen + "." + field
}

func thenKillPath(prefix string) string {
	return thenFieldPath(prefix, WatchThenKeyKill)
}

func thenRemountPath(prefix string) string {
	return thenFieldPath(prefix, WatchThenKeyRemount)
}

func thenMakeStepPath(prefix string) string {
	return thenFieldPath(prefix, WatchThenKeyMakeStep)
}
