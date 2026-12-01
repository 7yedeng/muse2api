package main

import "fmt"

// The protocol sends media requests as chat items; Kind is only a local result
// filter. Clarify the endpoint's contract only on new wire dispatches, preserving
// the original prompt verbatim, input fingerprint, references and native options.
func mediaIntentPrompt(prompt, kind string, count, referenceCount int) string {
	var instruction string
	switch kind {
	case "image":
		count = max(1, count)
		unit := "image"
		if count > 1 {
			unit = "images"
		}
		if referenceCount > 0 {
			instruction = fmt.Sprintf("Edit or transform the supplied reference image(s) according to the request above, producing exactly %d output %s.", count, unit)
		} else {
			instruction = fmt.Sprintf("Generate exactly %d %s according to the request above.", count, unit)
		}
		instruction += " The required output media type is image. Return the actual generated image file(s). Each output image must be a single still image."
	case "video":
		instruction = "Generate exactly one video according to the request above."
		if referenceCount > 0 {
			instruction = "Generate exactly one video from the supplied reference image(s) according to the request above."
		}
		instruction += " The required output media type is video. Return the actual generated video file."
	default:
		return prompt
	}
	return prompt + "\n\n[API media output requirement]\n" + instruction
}
