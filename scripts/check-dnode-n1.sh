#!/usr/bin/env bash
# Checks the locked runtime and verifies its required tests ran.
set -euo pipefail
export PYTHONPATH="$PWD${PYTHONPATH:+:$PYTHONPATH}"
python3 -m unittest tools.dshbundle.runtime_test -v
python3 tools/dshbundle/runtime.py engines
go test github.com/lumenlanai/kite/lib/agents -json -count=1 > "${N1_RESULTS:-n1-tests.json}"
python3 - "${N1_RESULTS:-n1-tests.json}" <<'PY'
import json, sys
rows=[json.loads(x) for x in open(sys.argv[1]) if x.strip()]
assert not any(x.get('Action') == 'skip' for x in rows), 'required tests have Skip'
passed={x.get('Test') for x in rows if x.get('Action')=='pass'}
required={'TestGTLOCK','TestGTLOCKGate','TestLockDigest','TestRuntimePaths','TestRuntimeStrictDecode','TestFirstManagedMinVersion','TestEmbeddedDSHLockIsValid'}
lock_cases = 'VersionZero VersionWrong VersionPrefix VersionPartial NodeVersionZero NodeVersionWrong MinVersionZero MinVersionWrong MinVersionOrder RevisionZero RevisionNegative SourceZero SourceHTTP SourceHost SourceProxy SourceSlash SourceUser SourceQuery SourceFragment PlatformsZero PlatformsMismatch NodeSHAZero NodeSHAWrong NodeSizeZero NodeSizeWrong NodeFileTraversal BundleSHAZero BundleSHAWrong BundleSizeZero BundleSizeWrong UnpackedSizeZero UnpackedSizeWrong FilesZero FilesWrong MaxRelPathZero MaxRelPathWrong ManifestSHAZero ManifestSHAWrong BundleFileTraversal'.split()
required |= {'TestGTLOCK/'+name for name in lock_cases}
required |= {'TestGTLOCKGate/'+name for name in ['pairId','gateRun','candidateSha','verifiedAt','stalePair']}
required |= {'TestLockDigest/'+name for name in ['source','minVersion','gates','package','version','integrity','nodeVersion','nodeSHA','bundleRevision','bundleSHA']}
required |= {'TestRuntimeStrictDecode/'+name for name in ['node','bundle','gate']}
required |= {'TestParseRejectsUnknownFields','TestDependencyTreeRejectsDrift','TestEmbeddedDependencyTreeIsLocked'}
assert required <= passed, f'missing required test names: {required-passed}' 
print(f'N1 Go test passes: {len(passed)}, Skip=0')
print('Required passing test names: ' + json.dumps(sorted(required)))
PY
