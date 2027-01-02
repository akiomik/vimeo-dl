# Test data

`video.mp4` and `audio.mp4` are fragmented tracks made from generated pictures and a generated tone:

```sh
ffmpeg -f lavfi -i testsrc2=s=64x36:r=30000/1001:d=1.2 -f lavfi -i sine=f=440:r=48000:d=1.2 \
  -map 0 -map 1 -map_metadata -1 -fflags +bitexact \
  -c:v libx264 -preset veryslow -crf 40 -bf 2 -g 18 -x264-params sei=0 -bsf:v filter_units=remove_types=6 \
  -c:a aac -b:a 32k -ac 1 -f dash -seg_duration 0.6 manifest.mpd
cat init-stream0.m4s chunk-stream0-*.m4s > video.mp4
cat init-stream1.m4s chunk-stream1-*.m4s > audio.mp4
```

The `.csv` files list the packets of `ffmpeg -i video.mp4 -i audio.mp4 -map 0:v:0 -map 1:a:0 -c copy combined.mp4` as FFprobe 6.1.1 reads them: presentation time, decode time, size, `K` for a sync sample, and the MD5 of the data.

`vimeo-video.mp4` and `vimeo-audio.mp4` say the same about time as the files from Vimeo: the video and its movie header count in frames of 1/24 s, and the audio has an edit list for its priming samples but no roll distance. FFmpeg writes a movie header in 1/1000 s unless told otherwise, which hides rounding faults. The sound has 44,928 samples, which is no whole number of video frames.

```sh
ffmpeg -f lavfi -i testsrc2=s=64x36:r=24:d=0.936 -f lavfi -i sine=f=440:r=48000:d=0.936 \
  -map 0 -map 1 -map_metadata -1 -fflags +bitexact \
  -c:v libx264 -preset veryslow -crf 40 -bf 2 -g 12 -x264-params sei=0 -bsf:v filter_units=remove_types=6 \
  -c:a aac -b:a 32k -ac 1 -f dash -seg_duration 0.4 \
  -format_options movie_timescale=24:video_track_timescale=24 manifest.mpd
cat init-stream0.m4s chunk-stream0-*.m4s > vimeo-video.mp4
cat init-stream1.m4s chunk-stream1-*.m4s > vimeo-audio.mp4
```
