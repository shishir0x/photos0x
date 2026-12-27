<script setup lang="ts">
import { computed, nextTick, ref, onMounted, watch } from 'vue'
import { ConfigManager } from '../bindings/app/core'
import { Dialogs, Events } from "@wailsio/runtime"
import { Label } from '@/components/ui/label'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'
import { Button } from '@/components/ui/button'
import {
    Tooltip,
    TooltipContent,
    TooltipTrigger,
} from '@/components/ui/tooltip'
import { Info, FolderPlus, Trash2, RefreshCw, Search } from '@lucide/vue'
import { toast } from 'vue-sonner'
import type { BackupPreviewResult } from '../bindings/app/core/models'
import { formatBytes } from '@/lib/utils'
import { uploadManager } from './utils/UploadManager'

import {
    NumberField,
    NumberFieldContent,
    NumberFieldDecrement,
    NumberFieldIncrement,
    NumberFieldInput,
} from '@/components/ui/number-field'

interface Settings {
    proxy: string
    useQuota: boolean
    saver: boolean
    recursive: boolean
    forceUpload: boolean
    pairLivePhotos: boolean
    skipIncompleteLivePhotos: boolean
    updateExistingPhotosToLive: boolean
    deleteFromHost: boolean
    disableUnsupportedFilesFilter: boolean
    setDateFromFilename: boolean
    uploadThreads: number
    maxUploadSpeedMBps: number
}

type BooleanSetting = Exclude<keyof Settings, 'proxy' | 'uploadThreads' | 'maxUploadSpeedMBps'>

const settings = ref<Settings>({
    proxy: '',
    useQuota: false,
    saver: false,
    recursive: false,
    forceUpload: false,
    pairLivePhotos: false,
    skipIncompleteLivePhotos: true,
    updateExistingPhotosToLive: false,
    deleteFromHost: false,
    disableUnsupportedFilesFilter: false,
    setDateFromFilename: false,
    uploadThreads: 0,
    maxUploadSpeedMBps: 0
})
const isHydrating = ref(true)

// ── Auto Backup ──────────────────────────────────────────────────────────────
const autoBackupEnabled = ref(false)
const autoBackupFolders = ref<string[]>([])
const autoBackupHydrating = ref(true)
const addFolderError = ref('')
const isScanningNow = ref(false)
const lastSyncedTime = ref<Date | null>(null)

const lastSyncedStatus = computed(() => {
    if (!autoBackupFolders.value.length) return 'Add a folder to begin'
    if (isScanningNow.value) return 'Scanning...'
    if (!lastSyncedTime.value) return 'Active (monitoring)'
    return `Last synced ${lastSyncedTime.value.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}`
})

const toggleSetting = (setting: BooleanSetting, enabled = true) => {
    if (!enabled) return
    settings.value[setting] = !settings.value[setting]
}

onMounted(async () => {
    try {
        const config = await ConfigManager.GetSettings()
        settings.value = {
            proxy: config.proxy || '',
            useQuota: config.useQuota || false,
            saver: config.saver || false,
            recursive: config.recursive || false,
            forceUpload: config.forceUpload || false,
            pairLivePhotos: config.pairLivePhotos || false,
            skipIncompleteLivePhotos: config.skipIncompleteLivePhotos ?? true,
            updateExistingPhotosToLive: config.updateExistingPhotosToLive || false,
            deleteFromHost: config.deleteFromHost || false,
            disableUnsupportedFilesFilter: config.disableUnsupportedFilesFilter || false,
            setDateFromFilename: config.setDateFromFilename || false,
            uploadThreads: config.uploadThreads || 1,
            maxUploadSpeedMBps: config.maxUploadSpeedMBps || 0
        }
    } finally {
        await nextTick()
        isHydrating.value = false
    }

    await refreshResumableCount()

    // Load auto-backup config
    try {
        const abCfg = await ConfigManager.GetAutoBackup()
        autoBackupEnabled.value = abCfg.enabled || false
        autoBackupFolders.value = [...(abCfg.folders || [])]
    } finally {
        await nextTick()
        autoBackupHydrating.value = false
    }

    // Update lastSyncedTime whenever an upload completes while auto-backup is active
    Events.On('uploadStop', () => {
        if (autoBackupEnabled.value) {
            lastSyncedTime.value = new Date()
        }
    })
})

function isDialogCancelled(e: unknown): boolean {
    const msg = e instanceof Error ? e.message : String(e)
    return /cancell?ed by user/i.test(msg)
}

async function addFolder() {
    addFolderError.value = ''
    try {
        const chosen = await Dialogs.OpenFile({
            CanChooseDirectories: true,
            CanChooseFiles: false,
            Title: 'Select backup folder'
        })
        if (!chosen) return
        const folderPath = Array.isArray(chosen) ? chosen[0] : chosen
        if (!folderPath || typeof folderPath !== 'string') return

        const updated = await ConfigManager.AddAutoBackupFolder(folderPath)
        autoBackupFolders.value = [...(updated || [])]
        if (autoBackupEnabled.value) {
            Events.Emit('restartAutoBackup', null)
        }
    } catch (e: unknown) {
        if (isDialogCancelled(e)) return
        addFolderError.value = e instanceof Error ? e.message : String(e)
    }
}

async function removeFolder(path: string) {
    try {
        const updated = await ConfigManager.RemoveAutoBackupFolder(path)
        autoBackupFolders.value = [...(updated || [])]
        if (autoBackupEnabled.value) {
            Events.Emit('restartAutoBackup', null)
        }
    } catch (e: unknown) {
        console.error('Failed to remove backup folder:', e)
    }
}

function triggerScanNow() {
    isScanningNow.value = true
    Events.Emit('triggerAutoBackupScan', null)
    const count = autoBackupFolders.value.length
    if (count > 0) {
        toast.info(`Scanning ${count} backup folder${count > 1 ? 's' : ''}...`, {
            duration: 3000,
            closeButton: true,
        })
    }
    setTimeout(() => {
        isScanningNow.value = false
    }, 2000)
}

// Watch for changes to proxy value and update backend
watch(() => settings.value.proxy, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetProxy(newValue)
})

// Create individual watchers for each boolean setting
watch(() => settings.value.useQuota, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetUseQuota(newValue)
})

watch(() => settings.value.saver, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetSaver(newValue)
})

watch(() => settings.value.recursive, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetRecursive(newValue)
})

watch(() => settings.value.forceUpload, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetForceUpload(newValue)
})

watch(() => settings.value.pairLivePhotos, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetPairLivePhotos(newValue)
    if (newValue && !settings.value.skipIncompleteLivePhotos) {
        settings.value.skipIncompleteLivePhotos = true
        await ConfigManager.SetSkipIncompleteLivePhotos(true)
    }
})

watch(() => settings.value.skipIncompleteLivePhotos, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetSkipIncompleteLivePhotos(newValue)
})

watch(() => settings.value.updateExistingPhotosToLive, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetUpdateExistingPhotosToLive(newValue)
})

watch(() => settings.value.deleteFromHost, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetDeleteFromHost(newValue)
})

watch(() => settings.value.disableUnsupportedFilesFilter, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetDisableUnsupportedFilesFilter(newValue)
})

watch(() => settings.value.setDateFromFilename, async (newValue) => {
    if (isHydrating.value) return
    await ConfigManager.SetSetDateFromFilename(newValue)
})

watch(() => settings.value.uploadThreads, async (newValue) => {
    if (isHydrating.value) return
    if (newValue < 1) {
        settings.value.uploadThreads = 1
    } else {
        await ConfigManager.SetUploadThreads(newValue)
    }
})

watch(() => settings.value.maxUploadSpeedMBps, async (newValue) => {
    if (isHydrating.value) return
    const val = Number(newValue)
    if (Number.isNaN(val) || val < 0) {
        settings.value.maxUploadSpeedMBps = 0
    } else {
        await ConfigManager.SetMaxUploadSpeedMBps(val)
    }
})

// ── Partial Upload Sessions ──────────────────────────────────────────────────
const resumableCount = ref(0)
const confirmClearResumable = ref(false)
const clearingResumable = ref(false)

async function refreshResumableCount() {
    try {
        resumableCount.value = await ConfigManager.GetResumableUploadCount()
    } catch {
        resumableCount.value = 0
    }
}

async function handleClearResumable() {
    if (uploadManager.state.isUploading) {
        toast.warning('Cannot clear partial uploads while an upload is in progress')
        return
    }
    if (!confirmClearResumable.value) {
        confirmClearResumable.value = true
        return
    }
    clearingResumable.value = true
    try {
        const deleted = await ConfigManager.ClearResumableUploads()
        confirmClearResumable.value = false
        await refreshResumableCount()
        toast.success(`Cleared ${deleted} partial upload session${deleted === 1 ? '' : 's'}`)
    } catch (e: unknown) {
        toast.error('Failed to clear partial uploads', {
            description: e instanceof Error ? e.message : String(e),
        })
    } finally {
        clearingResumable.value = false
    }
}

// ── Dry-Run Backup Preview ───────────────────────────────────────────────────
const previewLoading = ref(false)
const previewResult = ref<BackupPreviewResult | null>(null)
const previewError = ref('')

async function runBackupPreview() {
    previewError.value = ''
    try {
        const chosen = await Dialogs.OpenFile({
            Title: 'Select Folder to Preview Backup',
            CanChooseDirectories: true,
            CanChooseFiles: false,
            AllowsMultipleSelection: false,
        })
        if (!chosen) return
        const folderPath = Array.isArray(chosen) ? chosen[0] : chosen
        if (!folderPath || typeof folderPath !== 'string') return

        previewLoading.value = true
        previewResult.value = await ConfigManager.PreviewBackupFolder(folderPath)
    } catch (e: unknown) {
        if (isDialogCancelled(e)) return
        previewError.value = e instanceof Error ? e.message : String(e)
    } finally {
        previewLoading.value = false
    }
}

watch(autoBackupEnabled, async (newValue) => {
    if (autoBackupHydrating.value) return
    Events.Emit('setAutoBackupEnabled', newValue)
})
</script>

<template>
  <div class="flex flex-col gap-2.5 p-4 max-h-[500px] overflow-y-auto">
    <NumberField
      v-model="settings.uploadThreads"
      class="flex items-center justify-between"
    >
      <Label
        for="upload-threads"
        class="size-full"
      >Upload Threads</Label>
      <NumberFieldContent>
        <NumberFieldDecrement
          class="cursor-pointer"
          :disabled="settings.uploadThreads <= 1"
        />
        <NumberFieldInput />
        <NumberFieldIncrement class="cursor-pointer" />
      </NumberFieldContent>
    </NumberField>
    <div class="flex items-center justify-between">
      <Label
        for="use-quota"
        class="size-full cursor-pointer"
      >Use Quota</Label>
      <Switch
        id="use-quota"
        v-model="settings.useQuota"
      />
    </div>
    <div class="flex items-center justify-between">
      <Label
        for="saver-mode"
        class="size-full cursor-pointer"
      >Storage Saver Quality</Label>
      <Switch
        id="saver-mode"
        v-model="settings.saver"
      />
    </div>
    <div class="flex items-center justify-between">
      <Label
        for="recursive"
        class="size-full cursor-pointer"
      >Recursive Directory Upload</Label>
      <Switch
        id="recursive"
        v-model="settings.recursive"
      />
    </div>
    <div class="flex items-center justify-between">
      <div
        class="flex min-w-0 flex-1 cursor-pointer items-center gap-1.5"
        @click.self="toggleSetting('forceUpload')"
      >
        <Label
          for="force-upload"
          class="cursor-pointer"
        >Force Upload</Label>
        <Tooltip>
          <TooltipTrigger as-child>
            <button
              type="button"
              class="inline-flex size-5 shrink-0 cursor-help items-center justify-center rounded-full text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              aria-label="About Force Upload"
            >
              <Info class="size-3.5" />
            </button>
          </TooltipTrigger>
          <TooltipContent class="max-w-72">
            Applies to single files. Live Photo pairs always check both components for duplicates.
          </TooltipContent>
        </Tooltip>
      </div>
      <Switch
        id="force-upload"
        v-model="settings.forceUpload"
      />
    </div>
    <div class="flex items-center justify-between">
      <div
        class="flex min-w-0 flex-1 cursor-pointer items-center gap-1.5 pr-4"
        @click.self="toggleSetting('pairLivePhotos')"
      >
        <Label
          for="pair-live-photos"
          class="cursor-pointer"
        >Pair Apple Live Photos</Label>
        <Tooltip>
          <TooltipTrigger as-child>
            <button
              type="button"
              class="inline-flex size-5 shrink-0 cursor-help items-center justify-center rounded-full text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              aria-label="About Pair Apple Live Photos"
            >
              <Info class="size-3.5" />
            </button>
          </TooltipTrigger>
          <TooltipContent class="max-w-72">
            Identify Apple Live Photo image and MOV/MP4 pairs via embedded metadata and upload them as one item.
          </TooltipContent>
        </Tooltip>
      </div>
      <Switch
        id="pair-live-photos"
        v-model="settings.pairLivePhotos"
      />
    </div>
    <div
      class="flex items-center justify-between pl-4 transition-opacity"
      :class="settings.pairLivePhotos ? 'opacity-100' : 'opacity-45'"
    >
      <div
        class="flex min-w-0 flex-1 items-center gap-1.5 pr-4"
        :class="settings.pairLivePhotos ? 'cursor-pointer' : 'cursor-not-allowed'"
        @click.self="toggleSetting('skipIncompleteLivePhotos', settings.pairLivePhotos)"
      >
        <Label
          for="skip-incomplete-live-photos"
          :class="settings.pairLivePhotos ? 'cursor-pointer' : 'cursor-not-allowed'"
        >Skip Incomplete Live Photos</Label>
        <Tooltip>
          <TooltipTrigger as-child>
            <button
              type="button"
              class="inline-flex size-5 shrink-0 cursor-help items-center justify-center rounded-full text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              aria-label="About Skip Incomplete Live Photos"
            >
              <Info class="size-3.5" />
            </button>
          </TooltipTrigger>
          <TooltipContent class="max-w-72">
            Only upload Live Photos when both photo and video are available. If either is missing,
            don't upload the remaining file separately.
          </TooltipContent>
        </Tooltip>
      </div>
      <Switch
        id="skip-incomplete-live-photos"
        v-model="settings.skipIncompleteLivePhotos"
        :disabled="!settings.pairLivePhotos"
      />
    </div>
    <div
      class="flex items-center justify-between pl-4 transition-opacity"
      :class="settings.pairLivePhotos ? 'opacity-100' : 'opacity-45'"
    >
      <div
        class="flex min-w-0 flex-1 items-center gap-1.5 pr-4"
        :class="settings.pairLivePhotos ? 'cursor-pointer' : 'cursor-not-allowed'"
        @click.self="toggleSetting('updateExistingPhotosToLive', settings.pairLivePhotos)"
      >
        <Label
          for="update-existing-photos-to-live"
          :class="settings.pairLivePhotos ? 'cursor-pointer' : 'cursor-not-allowed'"
        >Update Existing Photos to Live Photos</Label>
        <Tooltip>
          <TooltipTrigger as-child>
            <button
              type="button"
              class="inline-flex size-5 shrink-0 cursor-help items-center justify-center rounded-full text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              aria-label="About Update Existing Photos to Live Photos"
            >
              <Info class="size-3.5" />
            </button>
          </TooltipTrigger>
          <TooltipContent class="max-w-72">
            If a static photo was already uploaded, re-upload it alongside its MOV/MP4 companion to upgrade it to a Live Photo. Both local photo and video files are required.
          </TooltipContent>
        </Tooltip>
      </div>
      <Switch
        id="update-existing-photos-to-live"
        v-model="settings.updateExistingPhotosToLive"
        :disabled="!settings.pairLivePhotos"
      />
    </div>
    <div class="flex items-center justify-between">
      <Label
        for="filter-unsupported"
        class="size-full cursor-pointer"
      >Disable Unsupported Files Filter</Label>
      <Switch
        id="filter-unsupported"
        v-model="settings.disableUnsupportedFilesFilter"
      />
    </div>
    <div class="flex items-center justify-between">
      <Label
        for="set-date-from-filename"
        class="size-full cursor-pointer"
      >Set Upload Date from Filename</Label>
      <Switch
        id="set-date-from-filename"
        v-model="settings.setDateFromFilename"
      />
    </div>
    <div class="flex items-center justify-between">
      <Label
        for="delete-host"
        class="size-full cursor-pointer"
      >Delete From Host After Upload</Label>
      <Switch
        id="delete-host"
        v-model="settings.deleteFromHost"
        variant="destructive"
      />
    </div>
    <div>
      <Input
        v-model="settings.proxy"
        type="text"
        placeholder="Proxy URL (optional)"
      />
    </div>
    <div class="flex items-center justify-between gap-2">
      <div>
        <Label
          for="max-speed"
          class="cursor-pointer"
        >Max Upload Speed (MB/s)</Label>
        <p class="text-[11px] text-muted-foreground">0 = Unlimited</p>
      </div>
      <Input
        id="max-speed"
        v-model.number="settings.maxUploadSpeedMBps"
        type="number"
        min="0"
        step="0.5"
        class="w-24 text-right tabular-nums"
      />
    </div>

    <!-- ── Partial Uploads section ─────────────────────────────────────── -->
    <div class="mt-2 border-t pt-3 flex flex-col gap-2">
      <div class="flex items-center justify-between text-xs">
        <div>
          <span class="font-semibold text-sm">Partial Uploads</span>
          <p class="text-muted-foreground">
            {{ resumableCount }} saved resumable session{{ resumableCount === 1 ? '' : 's' }}
          </p>
        </div>
        <div class="flex items-center gap-1.5">
          <Button
            v-if="confirmClearResumable"
            type="button"
            variant="ghost"
            size="sm"
            class="h-7 px-2 text-xs"
            @click="confirmClearResumable = false"
          >
            Cancel
          </Button>
          <Button
            type="button"
            :variant="confirmClearResumable ? 'destructive' : 'outline'"
            size="sm"
            class="h-7 px-2.5 text-xs"
            :disabled="resumableCount === 0 || clearingResumable || uploadManager.state.isUploading"
            @click="handleClearResumable"
          >
            {{ confirmClearResumable ? `Confirm Clear (${resumableCount})` : 'Clear Stale' }}
          </Button>
        </div>
      </div>
    </div>

    <!-- ── Auto Backup section ─────────────────────────────────────────── -->
    <div class="mt-3 border-t pt-3 flex flex-col gap-2.5">
      <div class="flex items-center justify-between">
        <div>
          <Label for="auto-backup-toggle" class="cursor-pointer font-semibold">Auto Backup</Label>
          <p class="text-xs text-muted-foreground">Automatically scan and backup photos from folders</p>
        </div>
        <Switch
          id="auto-backup-toggle"
          v-model="autoBackupEnabled"
        />
      </div>

      <!-- Status row: focused & informative -->
      <div v-if="autoBackupEnabled" class="flex items-center justify-between text-xs py-1.5 px-2.5 rounded-md bg-muted/50 border border-border/40">
        <span class="text-muted-foreground">Status</span>
        <div class="flex items-center gap-2">
          <div class="flex items-center gap-1.5 font-medium">
            <span
              class="size-2 rounded-full"
              :class="autoBackupFolders.length ? 'bg-emerald-500 animate-pulse' : 'bg-muted-foreground/40'"
            />
            <span>{{ lastSyncedStatus }}</span>
          </div>
          <button
            v-if="autoBackupFolders.length"
            type="button"
            class="shrink-0 p-0.5 text-muted-foreground hover:text-foreground cursor-pointer transition-colors focus:outline-none"
            :title="isScanningNow ? 'Scanning...' : 'Scan now'"
            :disabled="isScanningNow"
            @click="triggerScanNow"
          >
            <RefreshCw class="size-3" :class="{ 'animate-spin': isScanningNow }" />
          </button>
        </div>
      </div>

      <!-- Folder list -->
      <div v-if="autoBackupFolders.length" class="flex flex-col gap-1 max-h-36 overflow-y-auto">
        <div
          v-for="folder in autoBackupFolders"
          :key="folder"
          class="flex items-center justify-between gap-2 rounded-md bg-muted px-2 py-1 text-sm"
        >
          <span class="truncate text-xs text-muted-foreground" :title="folder">{{ folder }}</span>
          <button
            type="button"
            class="shrink-0 text-destructive hover:text-destructive/80 cursor-pointer"
            aria-label="Remove folder"
            @click="removeFolder(folder)"
          >
            <Trash2 class="size-3.5" />
          </button>
        </div>
      </div>
      <p v-else class="text-xs text-muted-foreground">No backup folders configured yet.</p>

      <!-- Add folder button -->
      <div class="flex gap-2">
        <Button
          type="button"
          variant="outline"
          size="sm"
          class="flex-1 gap-1.5 cursor-pointer text-xs"
          @click="addFolder"
        >
          <FolderPlus class="size-4" />
          Add Backup Folder
        </Button>
        <Button
          type="button"
          variant="outline"
          size="sm"
          class="gap-1.5 cursor-pointer text-xs"
          :disabled="previewLoading"
          @click="runBackupPreview"
        >
          <Search class="size-3.5" />
          {{ previewLoading ? 'Scanning...' : 'Preview' }}
        </Button>
      </div>
      <p v-if="addFolderError" class="mt-1 text-xs text-destructive">{{ addFolderError }}</p>
      <p v-if="previewError" class="mt-1 text-xs text-destructive">{{ previewError }}</p>

      <!-- Dry-run preview summary -->
      <div
        v-if="previewResult"
        class="rounded-md border bg-muted/40 p-2.5 text-xs space-y-1"
      >
        <div class="flex items-center justify-between font-medium">
          <span class="truncate" :title="previewResult.folder">Dry-Run: {{ previewResult.folder }}</span>
          <button
            type="button"
            class="text-muted-foreground hover:text-foreground ml-2 shrink-0"
            @click="previewResult = null"
          >
            ×
          </button>
        </div>
        <div class="grid grid-cols-2 gap-x-3 gap-y-0.5 text-[11px] text-muted-foreground tabular-nums">
          <span>Total files: <strong class="text-foreground">{{ previewResult.totalFiles }}</strong></span>
          <span>Supported: <strong class="text-foreground">{{ previewResult.supportedFiles }}</strong></span>
          <span>Already backed up: <strong class="text-foreground">{{ previewResult.alreadyBackedUp }}</strong></span>
          <span>New to upload: <strong class="text-primary">{{ previewResult.newFiles }}</strong></span>
          <span>Unsupported: <strong class="text-foreground">{{ previewResult.unsupportedFiles }}</strong></span>
          <span>Est. size: <strong class="text-foreground">{{ formatBytes(previewResult.estimatedUploadBytes) }}</strong></span>
        </div>
      </div>
    </div>
  </div>
</template>
