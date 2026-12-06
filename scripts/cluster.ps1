# SPDX-License-Identifier: AGPL-3.0-only
# Operator helper for the Carbon GPU cluster container groups (540p + 720p shared, 1080p separate).
# Reads CARBON_CLUSTER_API_URL / CARBON_CLUSTER_API_KEY_HEADER / CARBON_CLUSTER_API_KEY / CARBON_CLUSTER_PROJECT
# (same names as Rosales) from the environment or from -EnvFile. Worker settings come from -WorkerEnvFile and
# are set as container environment variables; they are never printed.
#
#   ./scripts/cluster.ps1 -Action classes                      # AV1-NVENC capable GPU classes + live prices
#   ./scripts/cluster.ps1 -Action availability                 # live availability for those classes
#   ./scripts/cluster.ps1 -Action create -Image <ref> -WorkerEnvFile worker.env   # creates STOPPED groups
#   ./scripts/cluster.ps1 -Action status | stop | delete
#   ./scripts/cluster.ps1 -Action stop -Groups 540p,720p   # target the legacy groups explicitly
param(
	[ValidateSet('classes', 'availability', 'create', 'update', 'status', 'stop', 'delete')]
	[string]$Action = 'status',
	[string]$EnvFile = '',
	[string]$WorkerEnvFile = '',
	[string]$Image = '',
	[string]$Prefix = 'kirakira-carbon',
	[string]$Priority = 'batch',
	# Skip GPU classes whose live price at -Priority exceeds this (USD/hour).
	[double]$MaxPrice = 0.10,
	# GPU classes the container groups may run on (exact class names from the cluster API).
	[string[]]$Gpus = @('RTX 5060 (8 GB)', 'RTX 4060 (8 GB)'),
	[Alias('Tiers')]
	[ValidateSet('540p-720p', '1080p', '540p', '720p')]
	[string[]]$Groups = @('540p-720p', '1080p')
)
$ErrorActionPreference = 'Stop'
$groupTiers = @{ '540p-720p' = '540p,720p'; '1080p' = '1080p' }

function Read-EnvFile([string]$path) {
	$values = @{}
	if ($path) {
		foreach ($line in Get-Content $path) {
			if ($line -match '^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$') { $values[$Matches[1]] = $Matches[2].Trim().Trim('"') }
		}
	}
	return $values
}
$fileEnv = Read-EnvFile $EnvFile
function Setting([string]$name) { if ($fileEnv[$name]) { return $fileEnv[$name] }; return [Environment]::GetEnvironmentVariable($name) }
$apiKey = Setting 'CARBON_CLUSTER_API_KEY'; $keyHeader = Setting 'CARBON_CLUSTER_API_KEY_HEADER'
$orgUrl = (Setting 'CARBON_CLUSTER_API_URL'); $project = Setting 'CARBON_CLUSTER_PROJECT'
if (-not $apiKey -or -not $keyHeader -or -not $orgUrl -or -not $project) {
	throw 'CARBON_CLUSTER_API_URL, CARBON_CLUSTER_API_KEY_HEADER, CARBON_CLUSTER_API_KEY and CARBON_CLUSTER_PROJECT are required'
}
$orgUrl = $orgUrl.TrimEnd('/')
$headers = @{ $keyHeader = $apiKey }
$groupsUrl = "$orgUrl/projects/$project/containers"

# av1_nvenc needs Ada Lovelace (RTX 40) or Blackwell (RTX 50); older classes would only fail the probe.
function Av1Classes {
	(Invoke-RestMethod -Headers $headers "$orgUrl/gpu-classes").items |
		Where-Object { $_.name -match '^RTX (40[5-9]0|50[5-9]0)' -and $_.name -notmatch 'Ada' } |
		Where-Object { $Gpus -contains $_.name } |
		Where-Object { [double](($_.prices | Where-Object priority -eq $Priority).price) -le $MaxPrice }
}

switch ($Action) {
	'classes' {
		Av1Classes | Sort-Object { [double](($_.prices | Where-Object priority -eq $Priority).price) } |
			ForEach-Object { '{0,-28} {1}  {2}=${3}/h' -f $_.name, $_.id, $Priority, (($_.prices | Where-Object priority -eq $Priority).price) }
	}
	'availability' {
		$ids = @(Av1Classes | ForEach-Object id)
		$body = @{ gpu_classes = $ids; cpu = 4; memory = 8192; storage_amount = 50GB } | ConvertTo-Json
		Invoke-RestMethod -Method Post -Headers $headers -ContentType 'application/json' -Body $body "$orgUrl/availability/sce-gpu-availability" | ConvertTo-Json
	}
	{ $_ -in 'create', 'update' } {
		if (-not $Image) { throw '-Image is required' }
		foreach ($suffix in $Groups) {
			if (-not $groupTiers.ContainsKey($suffix)) { throw "Legacy group $suffix can only be queried, stopped or deleted" }
		}
		$worker = Read-EnvFile $WorkerEnvFile
		foreach ($name in 'ROSALES_BASE_URL', 'ROSALES_WORKER_TOKEN', 'R2_ENDPOINT_URL', 'R2_SOURCE_BUCKET', 'R2_DASH_BUCKET') {
			if (-not $worker[$name]) { throw "$name missing from -WorkerEnvFile" }
		}
		foreach ($name in $worker.Keys) {
			if ($name -match '^R2_(SOURCE|PLAYBACK)_(ACCESS_KEY_ID|SECRET_ACCESS_KEY)$|^CARBON_CLUSTER_') { throw "$name must not be given to GPU workers" }
		}
		$ids = @(Av1Classes | ForEach-Object id)
		foreach ($suffix in $Groups) {
			$environment = [ordered]@{}
			foreach ($name in $worker.Keys) {
				if ($name -ne 'CARBON_MAX_JOBS') { $environment[$name] = $worker[$name] }
			}
			$environment['CARBON_TIER'] = $groupTiers[$suffix]
			$environment['CARBON_IDLE_POLL_SECONDS'] = '5'
			$environment['CARBON_VIDEO_ENCODER'] = 'av1_nvenc'
			$environment['CARBON_REQUIRE_NVENC'] = 'true'
			$environment['CARBON_R2_CREDENTIALS'] = 'rosales'
			if (-not $environment['CARBON_NODE_REJECT_URL']) { $environment['CARBON_NODE_REJECT_URL'] = 'http://169.254.169.254/v1/reallocate' }
			# 2 MB/s floor: a 1 GB source must finish downloading within about 8 minutes on a kept node.
			if (-not $environment['CARBON_MIN_DOWNLOAD_BYTES_PER_SECOND']) { $environment['CARBON_MIN_DOWNLOAD_BYTES_PER_SECOND'] = '2097152' }
			if (-not $environment['CARBON_DOWNLOAD_GRACE_SECONDS']) { $environment['CARBON_DOWNLOAD_GRACE_SECONDS'] = '60' }
			if (-not $environment['CARBON_NVENC_PROFILE']) { $environment['CARBON_NVENC_PROFILE'] = 'balanced' }
			$container = [ordered]@{
				image                 = $Image
				resources             = [ordered]@{ cpu = 4; memory = 8192; gpu_classes = $ids; storage_amount = 50GB }
				environment_variables = $environment
				priority              = $Priority
			}
			# No startup/liveness probe: Carbon serves no traffic, and the entrypoint already runs a real
			# NVENC encode before claiming. A failed check exits 3, so the cluster restarts or moves the instance.
			$name = "$Prefix-$suffix"
			if ($Action -eq 'create') {
				$body = [ordered]@{
					name = $name; display_name = $name; container = $container; replicas = 1
					restart_policy = 'always'; autostart_policy = $false
				} | ConvertTo-Json -Depth 8
				# 201 Created carries a Location header; do not follow it.
				$bodyFile = New-TemporaryFile
				try {
					[IO.File]::WriteAllText($bodyFile, $body)
					$status = curl.exe -s -o NUL -w '%{http_code}' -X POST -H "${keyHeader}: $apiKey" -H 'Content-Type: application/json' --data-binary "@$bodyFile" $groupsUrl
				} finally { Remove-Item $bodyFile }
				if ($status -ne '201') { throw "create $name failed: HTTP $status" }
			} else {
				# JSON Merge Patch removes a legacy environment key only when it is explicitly null.
				$environment['CARBON_MAX_JOBS'] = $null
				$body = [ordered]@{ container = $container; replicas = 1 } | ConvertTo-Json -Depth 8
				$null = Invoke-RestMethod -Method Patch -Headers $headers -ContentType 'application/merge-patch+json' -Body $body "$groupsUrl/$name"
			}
			"$Action $name (stopped until Rosales starts it)"
		}
	}
	'status' {
		foreach ($suffix in $Groups) {
			$name = "$Prefix-$suffix"
			try {
				$group = Invoke-RestMethod -Headers $headers "$groupsUrl/$name"
				$instances = (Invoke-RestMethod -Headers $headers "$groupsUrl/$name/instances").instances
				'{0,-24} status={1,-10} replicas={2} instances=[{3}]' -f $name, $group.current_state.status, $group.replicas,
					(($instances | ForEach-Object { "$($_.state)$(if ($_.ready) { '/ready' })" }) -join ',')
			} catch { '{0,-24} {1}' -f $name, $_.Exception.Message }
		}
	}
	'stop' {
		foreach ($suffix in $Groups) {
			try { $null = Invoke-RestMethod -Method Post -Headers $headers "$groupsUrl/$Prefix-$suffix/stop"; "stopped $Prefix-$suffix" }
			catch { "$Prefix-${suffix}: $($_.Exception.Message)" }
		}
	}
	'delete' {
		foreach ($suffix in $Groups) {
			try { $null = Invoke-RestMethod -Method Delete -Headers $headers "$groupsUrl/$Prefix-$suffix"; "deleted $Prefix-$suffix" }
			catch { "$Prefix-${suffix}: $($_.Exception.Message)" }
		}
	}
}
