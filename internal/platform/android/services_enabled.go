//go:build android || nsgoandroidhost

package android

import (
	"bytes"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/imageload"
	"github.com/nsgo-dev/nsgo/internal/platform/svgdecode"
)

// Optional services linked only when core calls their enablers.
var (
	andImages            driver.Service[func(*surface, *treeView, *driver.MountBatch, *[]pixelFrame) ([]uint32, []imageLoad)]
	andImageLoad         driver.Service[func(*surface, imageLoad)]
	andImageSizes        driver.Service[func(*surface, uint32, driver.MountItem)]
	andImageCacheLimit   driver.Service[func(int64)]
	andImageKeep         driver.Service[func(any, string)]
	andImageRelease      driver.Service[func(any, string)]
	andImageReleaseOwner driver.Service[func(any)]
	andCameras           driver.Service[func(*surface, uint32, *driver.MountBatch) *driver.MountBatch]
	andScanReports       driver.Service[func(*surface, *reader)]
	andDiscoveries       driver.Service[func(*surface, uint32, uint32, *driver.DiscoveryRequest)]
	andDiscoveryReplies  driver.Service[func(*surface, *reader)]
	andDiskSpaces        driver.Service[func(*surface, uint32, uint32, string)]
	andDiskSpaceReplies  driver.Service[func(*surface, *reader)]
	andNowPlaying        driver.Service[func(*surface, uint32, *driver.NowPlayingUpdate)]
	andNowPlayingCmd     driver.Service[func(*surface, *reader)]
	andAgeSignals        driver.Service[func(*surface, uint32, uint32)]
	andAgeSignalsReply   driver.Service[func(*surface, []byte)]
	andPurchases         driver.Service[func(*surface, uint32, uint32, *driver.PurchaseRequest)]
	andPurchasesReply    driver.Service[func(*surface, []byte)]
	andAudioStage        driver.Service[func(*surface, uint32, *driver.MountBatch)]
	andAudioLimit        driver.Service[func(*surface, uint32, *driver.MountBatch) *driver.MountBatch]
	andAudioReport       driver.Service[func(*surface, *reader)]
	andAudioOutReport    driver.Service[func(*surface, *reader)]
	andSensors           driver.Service[func(*surface, []byte)]
	andSensorWrite       driver.Service[func(*writer, uint32, driver.SensorRequest)]
	andSpeaks            driver.Service[func(driver.Event, string) *driver.SpeakEvent]
	andOpenDir           driver.Service[func(*surface, uint32, uint32, string)]
	andReleaseDir        driver.Service[func(*surface, uint32, uint32, string)]
	andPickFolders       driver.Service[func(*surface, uint64)]
	andFolderReply       driver.Service[func(*surface, *reader)]
)

func enableImageCacheOps() {
	andImageCacheLimit.Enable(imageload.SetCacheLimit)
	andImageKeep.Enable(imageload.Keep)
	andImageRelease.Enable(imageload.Release)
	andImageReleaseOwner.Enable(imageload.ReleaseOwner)
}

// EnableImages implements driver.ImageEnabler.
func (s *surface) EnableImages() {
	s.enableImageLoad()
	enableImageCacheOps()
	andImages.Enable((*surface).trackImages)
	andImageLoad.Enable((*surface).load)
}

// EnableCanvasImages implements driver.CanvasImageEnabler.
func (s *surface) EnableCanvasImages() {
	s.enableImageLoad()
	enableImageCacheOps()
}

// EnableImageSizes implements driver.ImageSizeEnabler.
func (s *surface) EnableImageSizes() {
	s.enableImageLoad()
	andImageSizes.Enable(func(s *surface, surfaceID uint32, it driver.MountItem) {
		go s.dispatchTo(surfaceID, imageload.Info(&it, svgdecode.ImageSize))
	})
}

// EnableCamera implements driver.CameraEnabler.
func (*surface) EnableCamera() {
	andCameras.Enable((*surface).withoutScans)
	andScanReports.Enable((*surface).scanReport)
}

// EnableDiscovery implements driver.DiscoveryEnabler.
func (*surface) EnableDiscovery() {
	andDiscoveries.Enable((*surface).discovery)
	andDiscoveryReplies.Enable((*surface).discoveryReply)
}

// EnableDiskSpace implements driver.DiskSpaceEnabler.
func (*surface) EnableDiskSpace() {
	andDiskSpaces.Enable((*surface).diskSpace)
	andDiskSpaceReplies.Enable((*surface).diskSpaceReply)
}

// EnableNowPlaying implements driver.NowPlayingEnabler.
func (*surface) EnableNowPlaying() {
	andNowPlaying.Enable((*surface).setNowPlaying)
	andNowPlayingCmd.Enable((*surface).nowPlayingCommand)
}

// EnableAgeRange implements driver.AgeRangeEnabler.
func (*surface) EnableAgeRange() {
	andAgeSignals.Enable((*surface).ageSignals)
	andAgeSignalsReply.Enable((*surface).ageSignalsReply)
}

// EnablePurchases implements driver.PurchaseEnabler.
func (s *surface) EnablePurchases() {
	if s == nil {
		andPurchases.Enable((*surface).purchase)
		andPurchasesReply.Enable((*surface).purchaseReply)
		return
	}
	s.purchasePendingMu.Lock()
	andPurchases.Enable((*surface).purchase)
	andPurchasesReply.Enable((*surface).purchaseReply)
	pending := s.purchasePending
	s.purchasePending = nil
	s.purchasePendingMu.Unlock()
	if len(pending) > 0 {
		go func() {
			for _, payload := range pending {
				s.purchaseReply(payload)
			}
		}()
	}
}

func (s *surface) receivePurchaseReply(payload []byte) {
	if fn, ok := andPurchasesReply.Get(); ok {
		fn(s, payload)
		return
	}
	s.purchasePendingMu.Lock()
	if fn, ok := andPurchasesReply.Get(); ok {
		s.purchasePendingMu.Unlock()
		fn(s, payload)
		return
	}
	s.purchasePending = append(s.purchasePending, bytes.Clone(payload))
	s.purchasePendingMu.Unlock()
}

// EnableAudio implements driver.AudioEnabler.
func (s *surface) EnableAudio() {
	s.enableImageLoad()
	andAudioStage.Enable((*surface).stageAudio)
	andAudioLimit.Enable(func(s *surface, surfaceID uint32, b *driver.MountBatch) *driver.MountBatch {
		for _, it := range b.Items {
			if it.Kind == driver.ItemAudio && it.Audio() != nil && it.Audio().Command == driver.AudioObserve {
				s.observeAudio(surfaceID)
			}
		}
		return s.soundVoices.limit(surfaceID, withoutAudioLatencyReads(b, func(ev driver.Event) { s.dispatchTo(surfaceID, ev) }))
	})
	andAudioReport.Enable((*surface).audioReport)
	andAudioOutReport.Enable((*surface).audioOutputReport)
}

// EnableSensors implements driver.SensorEnabler.
func (*surface) EnableSensors() {
	andSensors.Enable(func(s *surface, payload []byte) {
		s.sensorReports.receive(payload, s.engine.Dispatch)
	})
	andSensorWrite.Enable(writeSensorRequest)
}

// EnableSpeak implements driver.SpeakEnabler.
func (*surface) EnableSpeak() {
	andSpeaks.Enable(readSpeak)
}

// EnableFilePickers implements driver.FilePickerEnabler.
func (*surface) EnableFilePickers() {
	andOpenDir.Enable((*surface).openDirectory)
	andReleaseDir.Enable((*surface).releaseDirectory)
	andPickFolders.Enable((*surface).pickFolders)
	andFolderReply.Enable((*surface).folderReply)
}

func (o *overlay) EnableImages()       { o.s.EnableImages() }
func (o *overlay) EnableCanvasImages() { o.s.EnableCanvasImages() }
func (o *overlay) EnableImageSizes()   { o.s.EnableImageSizes() }
func (*overlay) EnableCamera()         { (*surface)(nil).EnableCamera() }
func (*overlay) EnableDiscovery()      { (*surface)(nil).EnableDiscovery() }
func (*overlay) EnableDiskSpace()      { (*surface)(nil).EnableDiskSpace() }
func (*overlay) EnableNowPlaying()     { (*surface)(nil).EnableNowPlaying() }
func (*overlay) EnableAgeRange()       { (*surface)(nil).EnableAgeRange() }
func (o *overlay) EnablePurchases()    { o.s.EnablePurchases() }
func (o *overlay) EnableAudio()        { o.s.EnableAudio() }
func (*overlay) EnableSensors()        { (*surface)(nil).EnableSensors() }
func (*overlay) EnableSpeak()          { (*surface)(nil).EnableSpeak() }
func (*overlay) EnableFilePickers()    { (*surface)(nil).EnableFilePickers() }
