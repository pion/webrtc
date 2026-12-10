# play-from-disk-mpegts
play-from-disk-mpegts demonstrates how to send video to your browser from a MPEG-TS file saved to disk.

For an example of playing VP8/VP9/AV1 and Opus from disk see [play-from-disk](https://github.com/pion/webrtc/tree/main/examples/play-from-disk)

## Instructions
### Create MPEG-TS named `output.ts` that contains a H264 or H265 track
```
ffmpeg -i "$INPUT_FILE" -an -c:v libx264 -bf 0 -g 30 -b:v 2M output.ts
```

**Note**: `-bf 0` disables B-frames. Frames are sent in the order they are stored in the file, so a file with B-frames will not play back smoothly.

### Download play-from-disk-mpegts

```
go install github.com/pion/webrtc/v5/examples/play-from-disk-mpegts@latest
```

### Open play-from-disk example page
[jsfiddle.net](https://jsfiddle.net/8kup9mvn/) you should see two text-areas, 'Start Session' button and 'Copy browser SessionDescription to clipboard'

### Run play-from-disk-mpegts with your browsers Session Description as stdin
The `output.ts` you created should be in the same directory as `play-from-disk-mpegts`. In the jsfiddle press 'Copy browser Session Description to clipboard' or copy the base64 string manually.

Now use this value you just copied as the input to `play-from-disk-mpegts`

#### Linux/macOS
Run `echo $BROWSER_SDP | play-from-disk-mpegts`
#### Windows
1. Paste the SessionDescription into a file.
1. Run `play-from-disk-mpegts < my_file`

### Input play-from-disk-mpegts's Session Description into your browser
Copy the text that `play-from-disk-mpegts` just emitted and copy into the second text area in the jsfiddle

### Hit 'Start Session' in jsfiddle, enjoy your video!
A video should start playing in your browser above the input boxes. `play-from-disk-mpegts` will exit when the file reaches the end

Congrats, you have used Pion WebRTC! Now start building something cool
