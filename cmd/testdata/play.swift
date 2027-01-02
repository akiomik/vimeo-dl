// Reads a file to its end with AVFoundation, as QuickTime Player and Safari do,
// and prints how many frames and sound samples came out.
import AVFoundation

let asset = AVURLAsset(url: URL(fileURLWithPath: CommandLine.arguments[1]))
print("playable", try await asset.load(.isPlayable))
for track in try await asset.load(.tracks) {
  let reader = try AVAssetReader(asset: asset)
  let settings: [String: Any] = track.mediaType == .video
    ? [kCVPixelBufferPixelFormatTypeKey as String: kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange]
    : [AVFormatIDKey: kAudioFormatLinearPCM]
  let output = AVAssetReaderTrackOutput(track: track, outputSettings: settings)
  reader.add(output)
  reader.startReading()
  var samples = 0
  while let buffer = output.copyNextSampleBuffer() { samples += CMSampleBufferGetNumSamples(buffer) }
  print(track.mediaType.rawValue, samples, reader.status == .completed ? "completed" : "\(String(describing: reader.error))")
}
