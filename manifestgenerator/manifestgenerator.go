package manifestgenerator

import (
	"fmt"
	"path"

	"github.com/jordicenzano/go-ts-segmenter/manifestgenerator/hls"
	"github.com/jordicenzano/go-ts-segmenter/manifestgenerator/mediachunk"
	"github.com/jordicenzano/go-ts-segmenter/manifestgenerator/tspacket"
	"github.com/jordicenzano/go-ts-segmenter/uploaders/httpuploader"
	"github.com/jordicenzano/go-ts-segmenter/uploaders/s3uploader"
	"github.com/sirupsen/logrus"
)

// Version Indicates the package version
var Version = "1.1.0"

// HlsDefaultVersion to use
const HlsDefaultVersion int = 3

// ChunkInitTypes types indicates where to put the init data (PAT and PMT)
type ChunkInitTypes int

const (
	// ChunkNoIni Necessary if you choose manual PIDs selection
	ChunkNoIni ChunkInitTypes = iota

	//ChunkInit Creates the init segment
	ChunkInit

	//ChunkInitStart Adds PAT and PAT at each chunk start (CC will be broken)
	ChunkInitStart
)

const (
	//GhostPrefixDefault ghost chunk prefix
	GhostPrefixDefault = ".growing_"

	//ChunkFileNumberLength chunk filenumber length
	ChunkFileNumberLength = 5

	//ChunkFileExtensionDefault default chunk extension
	ChunkFileExtensionDefault = ".ts"

	//ChunkInitFileName Init chunk filename
	ChunkInitFileName = "init"
)

const (
	// ChunkLengthToleranceS Tolerance calculating chunk length
	ChunkLengthToleranceS = 0.25
)

// packetTableTypes
type packetTableTypes int

const (
	// PatTable PAT
	PatTable = iota

	// PmtTable PAT
	PmtTable
)

// initState
type initStates int

const (
	// InitNotIni no PAT / PMT saved
	InitNotIni = iota

	// InitsavedPAT PAT saved, needs PMT too
	InitsavedPAT

	// InitsavedPMT PMT and PAT saved
	InitsavedPMT
)

type options struct {
	log                *logrus.Logger
	chunkOutputType    mediachunk.OutputTypes
	manifestOutputType hls.OutputTypes
	baseOutPath        string
	chunkBaseFilename  string
	targetSegmentDurS  float64
	chunkInitType      ChunkInitTypes
	autoPIDs           bool
	videoPID           int
	audioPID           int
	manifestType       hls.ManifestTypes
	liveWindowSize     int
	lhlsAdvancedChunks int
	httpUploader       *httpuploader.HTTPUploader
	s3Uploader         *s3uploader.S3Uploader
}

// ManifestGenerator Creates the manifest and chunks the media
type ManifestGenerator struct {
	options options

	// Internal parsing data
	isInSync        bool
	bytesToNextSync int
	detectedPMTID   int

	// Current TS packet data
	tsPacket tspacket.TsPacket

	// Time counters
	chunkStartTimeS float64
	lastPCRS        float64

	// Packet counter
	processedPackets uint64

	//currentChunks info (1 element array for HLS)
	currentChunks     []mediachunk.Chunk
	currentChunkIndex uint64

	//currentChunk info
	initChunk *mediachunk.Chunk
	initState initStates

	// Packets used to save PAT and PMT (We know we'll break TS CC). Only used in ChunkInitStart mode
	tsInitPATPacket tspacket.TsPacket
	tsInitPMTPacket tspacket.TsPacket

	//Hls generator
	hlsChunklist hls.Hls

	//initialChunkCreation Flag tha indicates the first chunk[s] has been created
	fistChunkCreated bool

	// Errors collected while publishing chunks / manifests. They are returned
	// by Close, so callers can observe that some data never reached the origin.
	publishErrors []error

	// OnPublishError, if set, is called as soon as a chunk or the manifest can
	// not be published, so long running callers can react to it.
	OnPublishError func(error)
}

// New Creates a chunklistgenerator instance
func New(
	log *logrus.Logger,
	chunkOutputType mediachunk.OutputTypes,
	manifestOutputType hls.OutputTypes,
	baseOutPath string,
	chunkBaseFilename string,
	chunkListFilename string,
	targetSegmentDurS float64,
	chunkInitType ChunkInitTypes,
	autoPIDs bool,
	videoPID int,
	audioPID int,
	manifestType hls.ManifestTypes,
	liveWindowSize int,
	lhlsAdvancedChunks int,
	httpUploader *httpuploader.HTTPUploader,
	s3Uploader *s3uploader.S3Uploader,
) ManifestGenerator {
	if log == nil {
		log = logrus.New()
		log.SetLevel(logrus.DebugLevel)
	}

	chunklistFileName := path.Join(baseOutPath, chunkListFilename)

	mg := ManifestGenerator{
		options{
			log,
			chunkOutputType,
			manifestOutputType,
			baseOutPath,
			chunkBaseFilename,
			targetSegmentDurS,
			chunkInitType,
			autoPIDs,
			videoPID,
			audioPID,
			manifestType,
			liveWindowSize,
			lhlsAdvancedChunks,
			httpUploader,
			s3Uploader,
		},
		false,
		0,
		-1,
		tspacket.New(tspacket.TsDefaultPacketSize),
		-1.0,
		-1.0,
		0,
		nil,
		0,
		nil,
		InitNotIni,
		tspacket.New(tspacket.TsDefaultPacketSize),
		tspacket.New(tspacket.TsDefaultPacketSize),
		hls.New(
			log,
			manifestType,
			HlsDefaultVersion,
			true,
			targetSegmentDurS,
			liveWindowSize+lhlsAdvancedChunks,
			chunklistFileName,
			"",
			manifestOutputType,
			httpUploader,
			s3Uploader,
		),
		false,
		nil,
		nil,
	}

	return mg
}

func (mg *ManifestGenerator) resync(buf []byte) []byte {
	mg.isInSync = false

	start := 0
	for {
		if start < len(buf) {
			if buf[start] == 0x47 {
				mg.isInSync = true
				break
			} else {
				start++
			}
		} else {
			break
		}
	}

	return buf[start:]
}

func min(a, b int) int {
	if a < b {
		return a
	}

	return b
}

func (mg *ManifestGenerator) isSavingMediaPacket() bool {
	ret := false
	if !mg.options.autoPIDs {
		// Manual detection PIDs
		ret = true
	} else {
		if mg.options.chunkInitType == ChunkInit || mg.options.chunkInitType == ChunkInitStart {
			if mg.initState == InitsavedPMT {
				ret = true
			}
		} else if mg.options.chunkInitType == ChunkNoIni {
			ret = true
		}
	}

	return ret
}

func (mg *ManifestGenerator) saveInitPacket(tableType packetTableTypes) bool {
	if mg.options.chunkInitType == ChunkInit {
		return mg.addPacketToInitChunk(tableType)
	} else if mg.options.chunkInitType == ChunkInitStart {
		if tableType == PatTable || tableType == PmtTable {
			return mg.saveInitChunkPacket(tableType)
		}

		return false
	}

	return false
}

func (mg *ManifestGenerator) processPacket(forceChunk bool) bool {
	if !mg.tsPacket.Parse(mg.detectedPMTID) {
		return false
	}

	// Detect video & audio PIDs
	if mg.options.autoPIDs {
		pmtID := mg.tsPacket.GetPATdata()
		if pmtID >= 0 {
			mg.detectedPMTID = pmtID

			// Save PAT
			mg.saveInitPacket(PatTable)

			mg.options.log.Debug("Detected PAT. PMT ID: ", pmtID)
		}

		valid, Videoh264, AudioADTS, Other := mg.tsPacket.GetPMTdata()
		if valid {
			if len(Videoh264) > 0 {
				mg.options.videoPID = int(Videoh264[0])
			}
			if len(AudioADTS) > 0 {
				mg.options.audioPID = int(AudioADTS[0])
			}

			// Save PMT
			mg.saveInitPacket(PmtTable)

			mg.options.log.Debug("Detected PMT. VideoIDs: ", Videoh264, "AudiosIDs: ", AudioADTS, "Other: ", Other)
		}
	}

	pID := mg.tsPacket.GetPID()
	if pID == mg.options.videoPID {
		if mg.isSavingMediaPacket() {
			// Detect if we need to chunk it
			// It will chunk if detect an IDR point with PCR data
			if mg.tsPacket.IsRandomAccess(mg.options.videoPID) == true {
				mg.options.log.Debug("VIDEO: ", mg.tsPacket.String())
				pcrS := mg.tsPacket.GetPCRS()
				if pcrS >= 0 {
					mg.lastPCRS = pcrS

					if mg.chunkStartTimeS < 0 && pcrS >= 0 {
						mg.chunkStartTimeS = pcrS
					}
					durS := pcrS - mg.chunkStartTimeS
					if (durS + ChunkLengthToleranceS) > mg.options.targetSegmentDurS {
						_, nextInitialPCRS := mg.nextChunk(pcrS, mg.chunkStartTimeS, tspacket.MaxPCRSValue, false)

						mg.chunkStartTimeS = nextInitialPCRS
					}
				}
			}
			mg.addPacketToChunk()

		} else {
			mg.options.log.Debug("SKIPPED VIDEO PACKET, not init: ", mg.tsPacket.String())
		}
	} else if pID == mg.options.audioPID {
		if mg.isSavingMediaPacket() {
			mg.addPacketToChunk()
			mg.options.log.Debug("AUDIO: ", mg.tsPacket.String())
		} else {
			mg.options.log.Debug("SKIPPED AUDIO PACKET, not init: ", mg.tsPacket.String())
		}
	} else if pID >= 0 {
		mg.options.log.Debug("OTHER: ", mg.tsPacket.String())
	} else {
		fmt.Println("OUT OF SYNC!!!")
		return false
	}

	return true
}

func (mg *ManifestGenerator) addPacketToChunk() {

	if mg.currentChunks == nil {
		mg.createChunk(false)
	}

	if len(mg.currentChunks) > 0 {

		//In case we need to save PAT and PMT do it just before the 1st packet
		if mg.options.chunkInitType == ChunkInitStart && mg.currentChunks[0].IsEmpty() {
			// Save PAT and PMT first if available
			if mg.initState == InitsavedPMT {
				mg.currentChunks[0].AddData(mg.tsInitPATPacket.GetBuffer())
				mg.currentChunks[0].AddData(mg.tsInitPMTPacket.GetBuffer())
			}
		}

		err := mg.currentChunks[0].AddData(mg.tsPacket.GetBuffer())
		if err != nil {
			panic(err)
		}
	}
}

func (mg *ManifestGenerator) saveInitChunkPacket(tableType packetTableTypes) bool {
	ret := false

	if tableType == PatTable {
		if mg.initState == InitNotIni {
			// Save PAT
			mg.tsInitPATPacket = tspacket.CloneFrom(mg.tsPacket)
			mg.initState = InitsavedPAT
			ret = true
		}
	} else if tableType == PmtTable {
		if mg.initState == InitsavedPAT {
			// Save PMT
			mg.tsInitPMTPacket = tspacket.CloneFrom(mg.tsPacket)
			mg.initState = InitsavedPMT
			ret = true
		}
	}

	return ret
}

func (mg *ManifestGenerator) addPacketToInitChunk(tableType packetTableTypes) bool {
	ret := false
	saveData := false

	if tableType == PatTable {
		if mg.initState == InitNotIni { // We only save the 1st PAT PMT appeareance, so no dynamic updates are allowed
			if mg.initChunk == nil {
				// Create init chunk
				mg.createChunk(true)
			}
			saveData = true
		}
	} else if tableType == PmtTable {
		if mg.initState == InitsavedPAT {
			saveData = true
		}
	}

	if saveData {
		err := mg.initChunk.AddData(mg.tsPacket.GetBuffer())
		if err != nil {
			panic(err)
		}

		if tableType == PatTable {
			mg.initState = InitsavedPAT
		} else if tableType == PmtTable {
			mg.initState = InitsavedPMT

			mg.closeChunk(true, -1, false)
		}

		ret = true
	}

	return ret
}

func (mg *ManifestGenerator) hlsClose() {
	err := mg.hlsChunklist.CloseManifest(true)
	if err != nil {
		mg.recordPublishError(err)
	}
}

func (mg *ManifestGenerator) hlsAddChunk(isGrowing bool, fileName string, durationS float64, isDisco bool) {

	err := mg.hlsChunklist.AddChunk(hls.Chunk{IsGrowing: isGrowing, FileName: fileName, DurationS: durationS, IsDisco: isDisco}, true)
	if err != nil {
		mg.recordPublishError(err)
	}
}

// recordPublishError keeps track of any error that prevented a chunk or the
// manifest from being published, so it can be reported to the caller instead
// of being silently swallowed.
func (mg *ManifestGenerator) recordPublishError(err error) {
	if err == nil {
		return
	}
	mg.options.log.Error("Error publishing chunk / manifest. Err: ", err)
	mg.publishErrors = append(mg.publishErrors, err)

	if mg.OnPublishError != nil {
		mg.OnPublishError(err)
	}
}

// Errors returns the errors collected while publishing chunks and manifests.
func (mg *ManifestGenerator) Errors() []error {
	ret := make([]error, len(mg.publishErrors))
	copy(ret, mg.publishErrors)
	return ret
}

func (mg *ManifestGenerator) closeChunk(isInit bool, chunkDurationS float64, isFinalChunk bool) {
	// Close current

	if isInit == false {
		if mg.currentChunks != nil && len(mg.currentChunks) > 0 {
			currentChunk := mg.currentChunks[0]

			// The chunk is only published (added to the manifest) when its
			// contents have been completely delivered to the destination.
			errClose := currentChunk.Close(chunkDurationS)
			if errClose != nil {
				mg.recordPublishError(errClose)
				if mg.options.lhlsAdvancedChunks > 0 {
					// In LHLS the chunk was announced as growing before it was
					// complete, so it must be removed from the manifest.
					if errRemove := mg.hlsChunklist.RemoveChunk(currentChunk.GetFilename()); errRemove != nil {
						mg.recordPublishError(errRemove)
					}
				}
			} else {
				//NO LHLS
				if mg.options.lhlsAdvancedChunks <= 0 {
					mg.hlsAddChunk(false, currentChunk.GetFilename(), chunkDurationS, false)
					if mg.options.manifestType == hls.Vod {
						if isFinalChunk {
							mg.hlsClose()
						}
					}
				}
			}

			if len(mg.currentChunks) > 1 {
				// Remove 1st element
				mg.currentChunks = mg.currentChunks[1:]
			} else {
				// Empty array
				mg.currentChunks = mg.currentChunks[:0]
			}

			mg.currentChunkIndex++
		}
	} else {
		if mg.initChunk != nil {
			errClose := mg.initChunk.Close(-1)
			if errClose != nil {
				mg.recordPublishError(errClose)
			} else {
				mg.hlsChunklist.SetInitChunk(mg.initChunk.GetFilename())

				// We need to update version 7 for map chunks
				mg.hlsChunklist.SetHlsVersion(7)
			}

			mg.initChunk = nil
		}
	}

	return
}

func (mg *ManifestGenerator) createChunk(isInit bool) {
	// Close current
	if isInit {
		chunkInitOptions := mediachunk.Options{
			Log:                mg.options.log,
			OutputType:         mg.options.chunkOutputType,
			LHLS:               false,
			EstimatedDurationS: -1,
			FileNumberLength:   ChunkFileNumberLength,
			GhostPrefix:        GhostPrefixDefault,
			FileExtension:      ChunkFileExtensionDefault,
			BasePath:           mg.options.baseOutPath,
			ChunkBaseFilename:  ChunkInitFileName,
			HTTPUploader:       mg.options.httpUploader,
			S3Uploader:         mg.options.s3Uploader,
		}

		newChunk := mediachunk.New(0, chunkInitOptions)
		mg.initChunk = &newChunk

		err := mg.initChunk.InitializeChunk()
		if err != nil {
			panic(err)
		}
	} else {
		chunksToCreate := 1
		if mg.fistChunkCreated == false && mg.options.lhlsAdvancedChunks > 0 {
			chunksToCreate = mg.options.lhlsAdvancedChunks
			mg.fistChunkCreated = true
		}

		n := 0
		for n < chunksToCreate {
			chunkOptions := mediachunk.Options{
				Log:                mg.options.log,
				OutputType:         mg.options.chunkOutputType,
				LHLS:               false,
				EstimatedDurationS: mg.options.targetSegmentDurS,
				FileNumberLength:   ChunkFileNumberLength,
				GhostPrefix:        GhostPrefixDefault,
				FileExtension:      ChunkFileExtensionDefault,
				BasePath:           mg.options.baseOutPath,
				ChunkBaseFilename:  mg.options.chunkBaseFilename,
				HTTPUploader:       mg.options.httpUploader,
				S3Uploader:         mg.options.s3Uploader}

			if mg.options.lhlsAdvancedChunks > 0 {
				chunkOptions.LHLS = true
			}

			newChunk := mediachunk.New(mg.currentChunkIndex+uint64(len(mg.currentChunks)), chunkOptions)

			err := newChunk.InitializeChunk()
			if err != nil {
				panic(err)
			}

			// Add the advanced chunk to the manifest with target dur
			if mg.options.lhlsAdvancedChunks > 0 {
				mg.hlsAddChunk(true, newChunk.GetFilename(), mg.options.targetSegmentDurS, false)
			}

			mg.currentChunks = append(mg.currentChunks, newChunk)

			n++
		}
	}
	return
}

// Creates chunk and returns the initial time for the next chunk
func (mg *ManifestGenerator) nextChunk(currentPCRS float64, lastInitialPCRS float64, maxPCRs float64, isFinalChunk bool) (chunkDurationS float64, nextInitialPCRS float64) {
	chunkDurationS = -1.0
	nextInitialPCRS = currentPCRS

	if currentPCRS >= lastInitialPCRS {
		chunkDurationS = currentPCRS - lastInitialPCRS
	} else {
		// Detected possible PCR roll over
		mg.options.log.Info("Possible PCR rollover! lastInitialPCRS:", lastInitialPCRS, ", currentPCRS: ", currentPCRS, ", maxPCRs: ", maxPCRs)
		chunkDurationS = maxPCRs - currentPCRS + lastInitialPCRS
	}

	mg.options.log.Info("CHUNK! At PCRs: ", currentPCRS, ". ChunkDurS: ", chunkDurationS)

	mg.closeChunk(false, chunkDurationS, isFinalChunk)
	if !isFinalChunk {
		mg.createChunk(false)
	}

	return
}

// Close Closes manigest processing saving last data and last chunk.
// It returns an error if any chunk or manifest could not be published.
func (mg *ManifestGenerator) Close() error {
	//Generate last chunk
	mg.nextChunk(mg.lastPCRS, mg.chunkStartTimeS, tspacket.MaxPCRSValue, true)

	if len(mg.publishErrors) > 0 {
		return fmt.Errorf("%d chunk / manifest publish error(s), first one: %w", len(mg.publishErrors), mg.publishErrors[0])
	}

	return nil
}

// AddData current chunk
func (mg *ManifestGenerator) AddData(buf []byte) {
	if !mg.isInSync {
		buf = mg.resync(buf)

		if len(buf) > 0 {
			mg.bytesToNextSync = tspacket.TsDefaultPacketSize
		}
	}

	if len(buf) > 0 {
		addedSize := min(len(buf), mg.bytesToNextSync)
		mg.tsPacket.AddData(buf[:addedSize])

		mg.bytesToNextSync = mg.bytesToNextSync - addedSize

		buf = buf[addedSize:]
	}

	if mg.bytesToNextSync <= 0 {
		// Process packet
		if mg.processPacket(false) == false {
			mg.isInSync = false
		} else {
			mg.bytesToNextSync = tspacket.TsDefaultPacketSize
			mg.processedPackets++
			mg.tsPacket.Reset()
		}
	}

	if len(buf) > 0 {
		// Still data to process
		mg.AddData(buf[:])
	}

	return
}

func (mg ManifestGenerator) getNumProcessedPackets() uint64 {
	return mg.processedPackets
}
