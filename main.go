package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

// Response structures matching Python server exactly
type VideoGenerationResponse struct {
	VideoPath      string   `json:"video_path"`
	Filename       string   `json:"filename"`
	Model          string   `json:"model"`
	Prompt         string   `json:"prompt"`
	NegativePrompt *string  `json:"negative_prompt"`
	GenerationTime float64  `json:"generation_time"`
	FileSize       int64    `json:"file_size"`
	AspectRatio    string   `json:"aspect_ratio"`
	VideoURI       string   `json:"video_uri,omitempty"`
	InteractionID  string   `json:"interaction_id,omitempty"`
}

type VideoFileInfo struct {
	Filename string  `json:"filename"`
	Path     string  `json:"path"`
	Size     int64   `json:"size"`
	SizeMB   float64 `json:"size_mb"`
	Created  string  `json:"created"`
	Modified string  `json:"modified"`
}

type VideoListResponse struct {
	Videos     []VideoFileInfo `json:"videos"`
	TotalCount int             `json:"total_count"`
	OutputDir  string          `json:"output_dir"`
}

type VideoInfoResponse struct {
	Filename string `json:"filename"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Created  string `json:"created"`
	Modified string `json:"modified"`
}

// ReferenceImageArgs matches input parameters for reference images
type ReferenceImageArgs struct {
	ImagePath     string `json:"image_path"`
	PathAlias     string `json:"path,omitempty"`
	ReferenceType string `json:"reference_type,omitempty"`
	TypeAlias     string `json:"type,omitempty"`
}

// UnmarshalJSON implements custom JSON unmarshaling to handle string, integer, or object input.
func (r *ReferenceImageArgs) UnmarshalJSON(data []byte) error {
	// 1. Try parsing as a string (image path)
	var path string
	if err := json.Unmarshal(data, &path); err == nil {
		r.ImagePath = path
		r.ReferenceType = "ASSET"
		return nil
	}

	// 2. Try parsing as an integer (platform asset ID)
	var id int64
	if err := json.Unmarshal(data, &id); err == nil {
		r.ImagePath = fmt.Sprintf("%d", id)
		r.ReferenceType = "ASSET"
		return nil
	}

	// 3. Parse as a standard object
	type Alias ReferenceImageArgs
	var aux Alias
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = ReferenceImageArgs(aux)
	return nil
}

// Args structures for tool inputs
type GenerateVideoArgs struct {
	Prompt              string               `json:"prompt"`
	Model               string               `json:"model,omitempty"`
	AspectRatio         string               `json:"aspect_ratio,omitempty"`
	Resolution          string               `json:"resolution,omitempty"`
	DurationSeconds     *int32               `json:"duration_seconds,omitempty"`
	FPS                 *int32               `json:"fps,omitempty"`
	NegativePrompt      string               `json:"negative_prompt,omitempty"`
	EnhancePrompt       *bool                `json:"enhance_prompt,omitempty"`
	GenerateAudio       *bool                `json:"generate_audio,omitempty"`
	Seed                *int32               `json:"seed,omitempty"`
	PersonGeneration    string               `json:"person_generation,omitempty"`
	ReferenceImages     []ReferenceImageArgs `json:"reference_images,omitempty"`
	ReferenceImagesJSON string               `json:"reference_images_json,omitempty"`
}

type GenerateVideoFromImageArgs struct {
	Prompt    string `json:"prompt"`
	ImagePath string `json:"image_path"`
	Model     string `json:"model,omitempty"`
}

type ExtendVideoArgs struct {
	Prompt                string               `json:"prompt"`
	VideoURI              string               `json:"video_uri,omitempty"`
	VideoPath             string               `json:"video_path,omitempty"`
	PreviousInteractionID string               `json:"previous_interaction_id,omitempty"`
	Model                 string               `json:"model,omitempty"`
	AspectRatio           string               `json:"aspect_ratio,omitempty"`
	Resolution            string               `json:"resolution,omitempty"`
	DurationSeconds       *int32               `json:"duration_seconds,omitempty"`
	FPS                   *int32               `json:"fps,omitempty"`
	NegativePrompt        string               `json:"negative_prompt,omitempty"`
	EnhancePrompt         *bool                `json:"enhance_prompt,omitempty"`
	GenerateAudio         *bool                `json:"generate_audio,omitempty"`
	Seed                  *int32               `json:"seed,omitempty"`
	PersonGeneration      string               `json:"person_generation,omitempty"`
	ReferenceImages       []ReferenceImageArgs `json:"reference_images,omitempty"`
}

type SegmentArgs struct {
	Prompt          string               `json:"prompt"`
	ReferenceImages []ReferenceImageArgs `json:"reference_images,omitempty"`
}

type GenerateExtendedSequenceArgs struct {
	Prompts             []string             `json:"prompts,omitempty"`
	Segments            []SegmentArgs        `json:"segments,omitempty"`
	SegmentsJSON        string               `json:"segments_json,omitempty"`
	Model               string               `json:"model,omitempty"`
	AspectRatio         string               `json:"aspect_ratio,omitempty"`
	Resolution          string               `json:"resolution,omitempty"`
	DurationSeconds     *int32               `json:"duration_seconds,omitempty"`
	FPS                 *int32               `json:"fps,omitempty"`
	NegativePrompt      string               `json:"negative_prompt,omitempty"`
	EnhancePrompt       *bool                `json:"enhance_prompt,omitempty"`
	GenerateAudio       *bool                `json:"generate_audio,omitempty"`
	Seed                *int32               `json:"seed,omitempty"`
	PersonGeneration    string               `json:"person_generation,omitempty"`
	ReferenceImages     []ReferenceImageArgs `json:"reference_images,omitempty"`
	ReferenceImagesJSON string               `json:"reference_images_json,omitempty"`
}

type ExtendedSequenceResponse struct {
	CombinedVideoPath string                     `json:"combined_video_path,omitempty"`
	Segments          []VideoGenerationResponse `json:"segments"`
	CombinedSuccess   bool                       `json:"combined_success"`
	CombinedMessage   string                     `json:"combined_message"`
}

type GetVideoInfoArgs struct {
	VideoPath string `json:"video_path"`
}

var outputDir string

func main() {
	transportType := flag.String("transport", "stdio", "Transport type (stdio or sse)")
	host := flag.String("host", "127.0.0.1", "Host for SSE transport")
	port := flag.Int("port", 8080, "Port for SSE transport")
	cliOutputDir := flag.String("output-dir", "", "Directory to save generated videos")
	cliAPIKey := flag.String("api-key", "", "Gemini API key")
	flag.Parse()

	// 1. Resolve output directory
	outputDir = *cliOutputDir
	if outputDir == "" {
		outputDir = os.Getenv("VEO3_OUTPUT_DIR")
	}
	if outputDir == "" {
		outputDir = "./veo-output"
	}
	outputDir = filepath.Clean(outputDir)
	if abs, err := filepath.Abs(outputDir); err == nil {
		outputDir = abs
	}

	// Ensure output directory exists
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create output directory %s: %v\n", outputDir, err)
		os.Exit(1)
	}

	// 2. Validate Authentication
	apiKey, err := ValidateAuthentication(*cliAPIKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// 3. Initialize Gemini Client
	ctx := context.Background()
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{
			APIVersion: "v1beta",
			Timeout:    genai.Ptr(15 * time.Minute),
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize Gemini Client: %v\n", err)
		os.Exit(1)
	}

	// 4. Initialize MCP Server
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "MCP Veo 3 Video Generator",
		Version: "1.1.0",
	}, nil)

	// --- generate_video ---
	mcp.AddTool(s, &mcp.Tool{
		Name:        "generate_video",
		Description: "Text-to-Video & Reference-to-Video: Generate a video using Gemini Omni 1.2 Flash from a text prompt. Supports up to 6 reference_images to guide subject/style consistency (does NOT treat images as the first/starting frame).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt": map[string]any{
					"type":        "string",
					"description": "Text prompt describing the video to generate",
				},
				"model": map[string]any{
					"type":        "string",
					"description": "Video generation model to use (defaults to gemini-omni-1.2-flash; arbitrary custom models are also accepted)",
					"default":     "gemini-omni-1.2-flash",
				},
				"aspect_ratio": map[string]any{
					"type":        "string",
					"description": "Aspect ratio for the generated video: '16:9' (landscape) or '9:16' (portrait)",
					"enum":        []string{"16:9", "9:16"},
				},
				"resolution": map[string]any{
					"type":        "string",
					"description": "Resolution: '360p', '720p', '1080p', or '4k' (defaults to 720p)",
					"enum":        []string{"360p", "720p", "1080p", "4k"},
				},
				"duration_seconds": map[string]any{
					"type":        "integer",
					"description": "Duration of the clip in seconds (3 to 15 seconds for Gemini Omni 1.2 Flash)",
				},
				"fps": map[string]any{
					"type":        "integer",
					"description": "Frames per second",
				},
				"negative_prompt": map[string]any{
					"type":        "string",
					"description": "Explicitly state what should not be included in the video",
				},
				"enhance_prompt": map[string]any{
					"type":        "boolean",
					"description": "Whether to use prompt rewriting logic to enhance quality",
				},
				"generate_audio": map[string]any{
					"type":        "boolean",
					"description": "Whether to generate audio along with the video",
				},
				"seed": map[string]any{
					"type":        "integer",
					"description": "RNG seed for consistent results",
				},
				"person_generation": map[string]any{
					"type":        "string",
					"description": "Person generation policy: 'dont_allow' or 'allow_adult'",
					"enum":        []string{"dont_allow", "allow_adult"},
				},
				"reference_images": map[string]any{
					"type":        "array",
					"description": "Up to 3 reference images to preserve subject/style appearance (Veo 3.1 only)",
					"items": map[string]any{
						"anyOf": []map[string]any{
							{
								"type": "object",
								"properties": map[string]any{
									"image_path": map[string]any{
										"type":        "string",
										"description": "Path to the local reference image file",
									},
									"reference_type": map[string]any{
										"type":        "string",
										"description": "Reference type: 'ASSET' (guides subject/person details) or 'STYLE' (guides theme/colors)",
										"enum":        []string{"ASSET", "STYLE"},
									},
								},
								"required": []string{"image_path"},
							},
							{
								"type": "string",
								"description": "Local path or remote URL to the reference image file",
							},
							{
								"type": "integer",
								"description": "Asset/resource ID of the reference image",
							},
						},
					},
				},
				"reference_images_json": map[string]any{
					"type":        "string",
					"description": "Fallback JSON string for reference_images to bypass CLI array serialization bugs.",
				},
			},
			"required": []string{"prompt"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args json.RawMessage) (*mcp.CallToolResult, any, error) {
		var toolArgs GenerateVideoArgs
		if err := json.Unmarshal(args, &toolArgs); err != nil {
			return nil, nil, err
		}

		if strings.TrimSpace(toolArgs.Prompt) == "" {
			return formatJSONResult(nil, fmt.Errorf("prompt cannot be empty"))
		}

		model := toolArgs.Model
		prompt := toolArgs.Prompt

		parsedPrompt, detectedModel := parseModelAndPrompt(prompt)
		if detectedModel != "" {
			if model == "" {
				model = detectedModel
			}
			prompt = parsedPrompt
		}

		if model == "" {
			model = getDefaultModel()
		}

		// Resolve Reference Images
		if len(toolArgs.ReferenceImages) == 0 && toolArgs.ReferenceImagesJSON != "" {
			var parsedRefs []ReferenceImageArgs
			if err := json.Unmarshal([]byte(toolArgs.ReferenceImagesJSON), &parsedRefs); err == nil {
				toolArgs.ReferenceImages = parsedRefs
			}
		}
		refImages, err := resolveReferenceImages(toolArgs.ReferenceImages)
		if err != nil {
			return formatJSONResult(nil, err)
		}

		if isOmniModel(model) {
			res, err := generateOmniFromRefs(ctx, client, model, prompt, refImages, OmniVideoOptions{
				AspectRatio:     toolArgs.AspectRatio,
				Resolution:      toolArgs.Resolution,
				DurationSeconds: toolArgs.DurationSeconds,
				NegativePrompt:  toolArgs.NegativePrompt,
			})
			return formatJSONResult(res, err)
		}

		// Prepare legacy Veo Config
		config := &genai.GenerateVideosConfig{
			AspectRatio:      toolArgs.AspectRatio,
			Resolution:       toolArgs.Resolution,
			DurationSeconds:  toolArgs.DurationSeconds,
			FPS:              toolArgs.FPS,
			NegativePrompt:   toolArgs.NegativePrompt,
			GenerateAudio:    toolArgs.GenerateAudio,
			Seed:             toolArgs.Seed,
			PersonGeneration: toolArgs.PersonGeneration,
		}
		if toolArgs.EnhancePrompt != nil {
			config.EnhancePrompt = *toolArgs.EnhancePrompt
		}

		source := &genai.GenerateVideosSource{
			Prompt: prompt,
		}

		res, err := generateVideoHelper(ctx, client, model, source, config, refImages)
		return formatJSONResult(res, err)
	})

	// --- generate_video_from_image ---
	mcp.AddTool(s, &mcp.Tool{
		Name:        "generate_video_from_image",
		Description: "Image-to-Video: Generate a video from an image and text prompt, where the image is treated as the exact first frame (starter frame) and animates forward. Do NOT use this if you want the image to guide style/subject consistency (use generate_video with reference_images for that).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt": map[string]any{
					"type":        "string",
					"description": "Text prompt describing the video motion/action",
				},
				"image_path": map[string]any{
					"type":        "string",
					"description": "Path to the starting image file (can be absolute or relative to output directory)",
				},
				"model": map[string]any{
					"type":        "string",
					"description": "Video generation model to use (defaults to gemini-omni-1.2-flash; arbitrary custom models are also accepted)",
					"default":     "gemini-omni-1.2-flash",
				},
			},
			"required": []string{"prompt", "image_path"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args json.RawMessage) (*mcp.CallToolResult, any, error) {
		var toolArgs GenerateVideoFromImageArgs
		if err := json.Unmarshal(args, &toolArgs); err != nil {
			return nil, nil, err
		}

		if strings.TrimSpace(toolArgs.Prompt) == "" {
			return formatJSONResult(nil, fmt.Errorf("prompt cannot be empty"))
		}

		imagePath := strings.TrimSpace(toolArgs.ImagePath)
		if imagePath == "" {
			return formatJSONResult(nil, fmt.Errorf("image_path cannot be empty"))
		}

		resolvedImagePath, err := resolveSafePath(imagePath)
		if err != nil {
			return formatJSONResult(nil, err)
		}

		if _, err := os.Stat(resolvedImagePath); os.IsNotExist(err) {
			return formatJSONResult(nil, fmt.Errorf("image file not found: %s", resolvedImagePath))
		}

		model := toolArgs.Model
		prompt := toolArgs.Prompt

		parsedPrompt, detectedModel := parseModelAndPrompt(prompt)
		if detectedModel != "" {
			if model == "" {
				model = detectedModel
			}
			prompt = parsedPrompt
		}

		if model == "" {
			model = getDefaultModel()
		}

		// Read image bytes
		imageBytes, err := os.ReadFile(resolvedImagePath)
		if err != nil {
			return formatJSONResult(nil, fmt.Errorf("failed to read image file: %w", err))
		}

		mimeType := "image/jpeg"
		if strings.HasSuffix(strings.ToLower(resolvedImagePath), ".png") {
			mimeType = "image/png"
		} else if strings.HasSuffix(strings.ToLower(resolvedImagePath), ".webp") {
			mimeType = "image/webp"
		}

		if isOmniModel(model) {
			res, err := generateOmniFromFirstFrame(ctx, client, model, prompt, imageBytes, mimeType)
			return formatJSONResult(res, err)
		}

		img := &genai.Image{
			ImageBytes: imageBytes,
			MIMEType:   mimeType,
		}

		source := &genai.GenerateVideosSource{
			Prompt: prompt,
			Image:  img,
		}

		res, err := generateVideoHelper(ctx, client, model, source, nil, nil)
		return formatJSONResult(res, err)
	})

	// --- extend_video ---
	mcp.AddTool(s, &mcp.Tool{
		Name:        "extend_video",
		Description: "Extend a previously generated video (3-10s per turn, up to 30s total with Gemini Omni 1.2 Flash).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt": map[string]any{
					"type":        "string",
					"description": "Text prompt describing the extension action/motion",
				},
				"video_uri": map[string]any{
					"type":        "string",
					"description": "Gemini API URI of previously generated video to extend (starts with https:// or files/)",
				},
				"video_path": map[string]any{
					"type":        "string",
					"description": "Path to local video file of a previously generated video to extend",
				},
				"previous_interaction_id": map[string]any{
					"type":        "string",
					"description": "Optional Interaction ID from a previous Omni generation for turn-by-turn extension/editing",
				},
				"model": map[string]any{
					"type":        "string",
					"description": "Video generation model to use (defaults to gemini-omni-1.2-flash)",
					"default":     "gemini-omni-1.2-flash",
				},
				"aspect_ratio": map[string]any{
					"type":        "string",
					"description": "Aspect ratio (must match original video)",
					"enum":        []string{"16:9", "9:16"},
				},
				"resolution": map[string]any{
					"type":        "string",
					"description": "Resolution: '360p', '720p', '1080p', or '4k'",
					"enum":        []string{"360p", "720p", "1080p", "4k"},
				},
				"duration_seconds": map[string]any{
					"type":        "integer",
					"description": "Duration of the extension in seconds",
				},
				"fps": map[string]any{
					"type":        "integer",
					"description": "Frames per second",
				},
				"negative_prompt": map[string]any{
					"type":        "string",
					"description": "Explicitly state what should not be included in the extension",
				},
				"enhance_prompt": map[string]any{
					"type":        "boolean",
					"description": "Whether to use prompt rewriting logic",
				},
				"generate_audio": map[string]any{
					"type":        "boolean",
					"description": "Whether to generate audio along with the video",
				},
				"seed": map[string]any{
					"type":        "integer",
					"description": "RNG seed",
				},
				"person_generation": map[string]any{
					"type":        "string",
					"description": "Person generation policy: 'dont_allow' or 'allow_adult'",
					"enum":        []string{"dont_allow", "allow_adult"},
				},
			},
			"required": []string{"prompt"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args json.RawMessage) (*mcp.CallToolResult, any, error) {
		var toolArgs ExtendVideoArgs
		if err := json.Unmarshal(args, &toolArgs); err != nil {
			return nil, nil, err
		}

		if strings.TrimSpace(toolArgs.Prompt) == "" {
			return formatJSONResult(nil, fmt.Errorf("prompt cannot be empty"))
		}

		if toolArgs.VideoURI == "" && toolArgs.VideoPath == "" && toolArgs.PreviousInteractionID == "" {
			return formatJSONResult(nil, fmt.Errorf("either video_uri, video_path, or previous_interaction_id must be provided to extend a video"))
		}

		model := toolArgs.Model
		prompt := toolArgs.Prompt

		parsedPrompt, detectedModel := parseModelAndPrompt(prompt)
		if detectedModel != "" {
			if model == "" {
				model = detectedModel
			}
			prompt = parsedPrompt
		}

		if model == "" {
			model = getDefaultModel()
		}

		refImages, err := resolveReferenceImages(toolArgs.ReferenceImages)
		if err != nil {
			return formatJSONResult(nil, err)
		}

		if isOmniModel(model) {
			var video *genai.Video
			if toolArgs.PreviousInteractionID == "" {
				video, err = resolveVideo(ctx, client, toolArgs.VideoURI, toolArgs.VideoPath)
				if err != nil {
					return formatJSONResult(nil, err)
				}
			}
			res, err := generateOmniExtend(ctx, client, model, prompt, video, refImages, OmniVideoOptions{
				AspectRatio:           toolArgs.AspectRatio,
				Resolution:            toolArgs.Resolution,
				DurationSeconds:       toolArgs.DurationSeconds,
				NegativePrompt:        toolArgs.NegativePrompt,
				PreviousInteractionID: toolArgs.PreviousInteractionID,
			})
			return formatJSONResult(res, err)
		}

		// Legacy Veo path: reference images are not supported for Veo extensions
		if len(refImages) > 0 {
			fmt.Fprintf(os.Stderr, "Warning: Reference images are not supported for legacy Veo extensions. Skipping reference images.\n")
			refImages = nil
		}

		// Resolve the video source
		video, err := resolveVideo(ctx, client, toolArgs.VideoURI, toolArgs.VideoPath)
		if err != nil {
			return formatJSONResult(nil, err)
		}

		config := &genai.GenerateVideosConfig{
			AspectRatio:      toolArgs.AspectRatio,
			Resolution:       toolArgs.Resolution,
			DurationSeconds:  toolArgs.DurationSeconds,
			FPS:              toolArgs.FPS,
			NegativePrompt:   toolArgs.NegativePrompt,
			GenerateAudio:    toolArgs.GenerateAudio,
			Seed:             toolArgs.Seed,
			PersonGeneration: toolArgs.PersonGeneration,
		}
		if toolArgs.EnhancePrompt != nil {
			config.EnhancePrompt = *toolArgs.EnhancePrompt
		}

		source := &genai.GenerateVideosSource{
			Prompt: prompt,
			Video:  video,
		}

		res, err := generateVideoHelper(ctx, client, model, source, config, refImages)
		return formatJSONResult(res, err)
	})

	// --- generate_extended_sequence ---
	mcp.AddTool(s, &mcp.Tool{
		Name:        "generate_extended_sequence",
		Description: "Generate a sequence of extended videos from multiple sequential prompts. Supports global/per-segment reference_images to guide subject/style consistency (they are NOT used as starting frames). Automatically combines segments using ffmpeg if available.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompts": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "string",
					},
					"description": "List of sequential prompt strings. Simple mode (all segments will share global reference_images if provided).",
				},
				"segments": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"prompt": map[string]any{
								"type":        "string",
								"description": "Prompt for this segment",
							},
							"reference_images": map[string]any{
								"type": "array",
								"items": map[string]any{
									"anyOf": []map[string]any{
										{
											"type": "object",
											"properties": map[string]any{
												"image_path": map[string]any{
													"type":        "string",
													"description": "Absolute local path to image",
												},
												"reference_type": map[string]any{
													"type":        "string",
													"description": "Reference type: 'ASSET' or 'STYLE'",
												},
											},
											"required": []string{"image_path"},
										},
										{
											"type": "string",
											"description": "Local path or remote URL to the reference image file",
										},
										{
											"type": "integer",
											"description": "Asset/resource ID of the reference image",
										},
									},
								},
								"description": "Optional list of up to 3 reference images for this specific segment",
							},
						},
						"required": []string{"prompt"},
					},
					"description": "Advanced mode: List of sequential segments, each with its own prompt and optional reference images.",
				},
				"segments_json": map[string]any{
					"type":        "string",
					"description": "Fallback JSON string for segments to bypass CLI array serialization bugs.",
				},
				"model": map[string]any{
					"type":        "string",
					"description": "Video generation model to use (defaults to gemini-omni-1.2-flash)",
					"default":     "gemini-omni-1.2-flash",
				},
				"aspect_ratio": map[string]any{
					"type":        "string",
					"description": "Aspect ratio (must match original video)",
					"enum":        []string{"16:9", "9:16"},
				},
				"resolution": map[string]any{
					"type":        "string",
					"description": "Resolution: '360p', '720p', '1080p', or '4k'",
					"enum":        []string{"360p", "720p", "1080p", "4k"},
				},
				"duration_seconds": map[string]any{
					"type":        "integer",
					"description": "Duration of the extension in seconds",
				},
				"fps": map[string]any{
					"type":        "integer",
					"description": "Frames per second",
				},
				"negative_prompt": map[string]any{
					"type":        "string",
					"description": "Explicitly state what should not be included",
				},
				"enhance_prompt": map[string]any{
					"type":        "boolean",
					"description": "Whether to use prompt rewriting logic",
				},
				"generate_audio": map[string]any{
					"type":        "boolean",
					"description": "Whether to generate audio",
				},
				"seed": map[string]any{
					"type":        "integer",
					"description": "RNG seed",
				},
				"person_generation": map[string]any{
					"type":        "string",
					"description": "Person generation policy: 'dont_allow' or 'allow_adult'",
					"enum":        []string{"dont_allow", "allow_adult"},
				},
				"reference_images": map[string]any{
					"type": "array",
					"items": map[string]any{
						"anyOf": []map[string]any{
							{
								"type": "object",
								"properties": map[string]any{
									"image_path": map[string]any{
										"type":        "string",
										"description": "Absolute local path to image",
									},
									"reference_type": map[string]any{
										"type":        "string",
										"description": "Reference type: 'ASSET' or 'STYLE'",
									},
								},
								"required": []string{"image_path"},
							},
							{
								"type": "string",
								"description": "Local path or remote URL to the reference image file",
							},
							{
								"type": "integer",
								"description": "Asset/resource ID of the reference image",
							},
						},
					},
					"description": "Global reference images to use as fallback for segments that do not have their own reference_images specified.",
				},
				"reference_images_json": map[string]any{
					"type":        "string",
					"description": "Fallback JSON string for reference_images to bypass CLI array serialization bugs.",
				},
			},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args json.RawMessage) (*mcp.CallToolResult, any, error) {
		var toolArgs GenerateExtendedSequenceArgs
		if err := json.Unmarshal(args, &toolArgs); err != nil {
			return nil, nil, err
		}

		if len(toolArgs.Segments) == 0 && toolArgs.SegmentsJSON != "" {
			var parsed []SegmentArgs
			if err := json.Unmarshal([]byte(toolArgs.SegmentsJSON), &parsed); err == nil {
				toolArgs.Segments = parsed
			}
		}
		if len(toolArgs.ReferenceImages) == 0 && toolArgs.ReferenceImagesJSON != "" {
			var parsed []ReferenceImageArgs
			if err := json.Unmarshal([]byte(toolArgs.ReferenceImagesJSON), &parsed); err == nil {
				toolArgs.ReferenceImages = parsed
			}
		}

		var runSegments []SegmentArgs
		if len(toolArgs.Segments) > 0 {
			runSegments = toolArgs.Segments
		} else if len(toolArgs.Prompts) > 0 {
			for _, p := range toolArgs.Prompts {
				runSegments = append(runSegments, SegmentArgs{Prompt: p})
			}
		} else {
			return formatJSONResult(nil, fmt.Errorf("either prompts or segments array must be provided"))
		}

		model := toolArgs.Model
		if model == "" {
			model = getDefaultModel()
		}

		config := &genai.GenerateVideosConfig{
			AspectRatio:      toolArgs.AspectRatio,
			Resolution:       toolArgs.Resolution,
			DurationSeconds:  toolArgs.DurationSeconds,
			FPS:              toolArgs.FPS,
			NegativePrompt:   toolArgs.NegativePrompt,
			GenerateAudio:    toolArgs.GenerateAudio,
			Seed:             toolArgs.Seed,
			PersonGeneration: toolArgs.PersonGeneration,
		}
		if toolArgs.EnhancePrompt != nil {
			config.EnhancePrompt = *toolArgs.EnhancePrompt
		}

		// Resolve global fallback reference images if any
		globalRefImages, err := resolveReferenceImages(toolArgs.ReferenceImages)
		if err != nil {
			return formatJSONResult(nil, err)
		}

		var segments []VideoGenerationResponse
		var segmentPaths []string

		for i, seg := range runSegments {
			promptStr := strings.TrimSpace(seg.Prompt)
			if promptStr == "" {
				return formatJSONResult(nil, fmt.Errorf("prompt at index %d cannot be empty", i))
			}

			// Model autodetection inside inline prompt
			parsedPrompt, detectedModel := parseModelAndPrompt(promptStr)
			if detectedModel != "" {
				model = detectedModel
				promptStr = parsedPrompt
			}

			// Resolve reference images for this segment (fallback to global if segment specific ones are empty)
			var segmentRefImages []*genai.VideoGenerationReferenceImage
			if len(seg.ReferenceImages) > 0 {
				segmentRefImages, err = resolveReferenceImages(seg.ReferenceImages)
				if err != nil {
					return formatJSONResult(nil, err)
				}
			} else {
				segmentRefImages = globalRefImages
			}

			fmt.Fprintf(os.Stderr, "Generating segment %d/%d: %s\n", i+1, len(runSegments), promptStr)
			var res *VideoGenerationResponse
			if isOmniModel(model) {
				opts := OmniVideoOptions{
					AspectRatio:     toolArgs.AspectRatio,
					Resolution:      toolArgs.Resolution,
					DurationSeconds: toolArgs.DurationSeconds,
					NegativePrompt:  toolArgs.NegativePrompt,
				}
				if i == 0 {
					res, err = generateOmniFromRefs(ctx, client, model, promptStr, segmentRefImages, opts)
				} else {
					prevSegment := segments[i-1]
					opts.PreviousInteractionID = prevSegment.InteractionID
					var prevVideo *genai.Video
					if opts.PreviousInteractionID == "" && prevSegment.VideoURI != "" {
						prevVideo = &genai.Video{URI: prevSegment.VideoURI}
					}
					res, err = generateOmniExtend(ctx, client, model, promptStr, prevVideo, segmentRefImages, opts)
					if err != nil {
						fmt.Fprintf(os.Stderr, "Warning: Omni video extension failed (%v). Falling back to standalone video generation for segment %d.\n", err, i+1)
						opts.PreviousInteractionID = ""
						res, err = generateOmniFromRefs(ctx, client, model, promptStr, segmentRefImages, opts)
					}
				}
			} else {
				if i > 0 && (len(seg.ReferenceImages) > 0 || len(toolArgs.ReferenceImages) > 0) {
					fmt.Fprintf(os.Stderr, "Warning: Reference images are not supported for legacy Veo extended segments (Segment %d+). Skipping reference images for this segment.\n", i+1)
					segmentRefImages = nil
				}
				var source *genai.GenerateVideosSource
				if i == 0 {
					source = &genai.GenerateVideosSource{
						Prompt: promptStr,
					}
				} else {
					prevSegment := segments[i-1]
					source = &genai.GenerateVideosSource{
						Prompt: promptStr,
						Video: &genai.Video{
							URI: prevSegment.VideoURI,
						},
					}
				}

				res, err = generateVideoHelper(ctx, client, model, source, config, segmentRefImages)
				if err != nil && i > 0 {
					fmt.Fprintf(os.Stderr, "Warning: video extension failed (%v). Falling back to standalone video generation for segment %d.\n", err, i+1)
					standaloneSource := &genai.GenerateVideosSource{
						Prompt: promptStr,
					}
					var fallbackRefImages []*genai.VideoGenerationReferenceImage
					if len(seg.ReferenceImages) > 0 {
						fallbackRefImages, err = resolveReferenceImages(seg.ReferenceImages)
						if err != nil {
							return formatJSONResult(nil, err)
						}
					} else {
						fallbackRefImages = globalRefImages
					}
					res, err = generateVideoHelper(ctx, client, model, standaloneSource, config, fallbackRefImages)
				}
			}

			if err != nil {
				// If generation still fails (or first segment failed), return error
				return formatJSONResult(&ExtendedSequenceResponse{
					Segments:        segments,
					CombinedSuccess: false,
					CombinedMessage: fmt.Sprintf("Failed at segment %d: %v", i+1, err),
				}, nil)
			}

			segments = append(segments, *res)
			segmentPaths = append(segmentPaths, res.VideoPath)
		}

		// Try combining videos using ffmpeg
		combinedPath, err := combineVideosFFmpeg(segmentPaths)
		success := err == nil
		msg := "Successfully combined segments into a single video."
		if err != nil {
			msg = fmt.Sprintf("Combining segments skipped or failed: %v", err)
		}

		res := &ExtendedSequenceResponse{
			CombinedVideoPath: combinedPath,
			Segments:          segments,
			CombinedSuccess:   success,
			CombinedMessage:   msg,
		}

		return formatJSONResult(res, nil)
	})

	// --- list_generated_videos ---
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_generated_videos",
		Description: "List all generated videos in the output directory",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args json.RawMessage) (*mcp.CallToolResult, any, error) {
		fmt.Fprintf(os.Stderr, "Listing videos in output directory: %s\n", outputDir)
		res, err := listVideosHelper()
		return formatJSONResult(res, err)
	})

	// --- list_models ---
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_models",
		Description: "List available Gemini/Veo models and their supported actions",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args json.RawMessage) (*mcp.CallToolResult, any, error) {
		type modelInfo struct {
			Name             string   `json:"name"`
			DisplayName      string   `json:"display_name,omitempty"`
			SupportedActions []string `json:"supported_actions,omitempty"`
		}
		var models []modelInfo
		for m, err := range client.Models.All(ctx) {
			if err != nil {
				return formatJSONResult(nil, fmt.Errorf("failed to list models: %w", err))
			}
			models = append(models, modelInfo{
				Name:             m.Name,
				DisplayName:      m.DisplayName,
				SupportedActions: m.SupportedActions,
			})
		}
		return formatJSONResult(map[string]any{"models": models, "count": len(models)}, nil)
	})

	// --- get_video_info ---
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_video_info",
		Description: "Get detailed information about a video file",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"video_path": map[string]any{
					"type":        "string",
					"description": "Path to the video file (can be absolute or relative to output directory)",
				},
			},
			"required": []string{"video_path"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args json.RawMessage) (*mcp.CallToolResult, any, error) {
		var toolArgs GetVideoInfoArgs
		if err := json.Unmarshal(args, &toolArgs); err != nil {
			return nil, nil, err
		}

		videoPath := strings.TrimSpace(toolArgs.VideoPath)
		if videoPath == "" {
			return formatJSONResult(nil, fmt.Errorf("video_path cannot be empty"))
		}

		resolvedVideoPath, err := resolveSafePath(videoPath)
		if err != nil {
			return formatJSONResult(nil, err)
		}

		res, err := getVideoInfoHelper(resolvedVideoPath)
		return formatJSONResult(res, err)
	})

	// 5. Run Server
	switch *transportType {
	case "stdio":
		fmt.Fprintln(os.Stderr, "Veo 3 MCP Server running on stdio")
		if err := s.Run(ctx, &mcp.StdioTransport{}); err != nil {
			log.Fatalf("Stdio server failed: %v", err)
		}
	case "sse":
		handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
			return s
		}, nil)

		fmt.Fprintf(os.Stderr, "Veo 3 MCP Server running on SSE at %s:%d\n", *host, *port)
		if err := http.ListenAndServe(fmt.Sprintf("%s:%d", *host, *port), handler); err != nil {
			log.Fatalf("SSE server failed: %v", err)
		}
	default:
		log.Fatalf("Unknown transport type: %s", *transportType)
	}
}

// Helper function to resolve paths and avoid directory traversal
func resolveSafePath(userPath string) (string, error) {
	if filepath.IsAbs(userPath) {
		return filepath.Clean(userPath), nil
	}
	absRoot, err := filepath.Abs(outputDir)
	if err != nil {
		return "", err
	}
	resolved := filepath.Join(absRoot, userPath)
	if !strings.HasPrefix(resolved, absRoot) {
		return "", fmt.Errorf("security boundary violation: path escapes allowed output directory")
	}
	return resolved, nil
}

func ValidateAuthentication(cliKey string) (string, error) {
	fmt.Fprintln(os.Stderr, "DEBUG - Validating authentication...")

	if cliKey != "" {
		fmt.Fprintln(os.Stderr, "✓ Found API key from CLI argument")
		return cliKey, nil
	}
	if key := os.Getenv("VEO_GEMINI_API_KEY"); key != "" {
		fmt.Fprintln(os.Stderr, "✓ Found VEO_GEMINI_API_KEY environment variable")
		return key, nil
	}
	if key := os.Getenv("VEO_GOOGLE_API_KEY"); key != "" {
		fmt.Fprintln(os.Stderr, "✓ Found VEO_GOOGLE_API_KEY environment variable")
		return key, nil
	}
	if key := os.Getenv("GEMINI_API_KEY"); key != "" {
		fmt.Fprintln(os.Stderr, "✓ Found GEMINI_API_KEY environment variable")
		return key, nil
	}
	if key := os.Getenv("GOOGLE_API_KEY"); key != "" {
		fmt.Fprintln(os.Stderr, "✓ Found GOOGLE_API_KEY environment variable")
		return key, nil
	}
	if key := os.Getenv("GEMINI_CLI_APP"); key != "" {
		fmt.Fprintln(os.Stderr, "✓ Found GEMINI_CLI_APP environment variable")
		return key, nil
	}
	return "", fmt.Errorf("ERROR: No valid API key found. Please set GEMINI_API_KEY, GEMINI_CLI_APP, or other API key environment variable")
}

func findFileInSystem(basename string) string {
	searchDirs := []string{
		".",
	}
	for _, dir := range searchDirs {
		var found string
		_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if !info.IsDir() && info.Name() == basename {
				found = path
				return filepath.SkipAll
			}
			return nil
		})
		if found != "" {
			return found
		}
	}
	return ""
}

func downloadImage(url string) ([]byte, error) {
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download image from %s, status code: %d", url, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func resolveReferenceImages(images []ReferenceImageArgs) ([]*genai.VideoGenerationReferenceImage, error) {
	var refImages []*genai.VideoGenerationReferenceImage
	for _, imgArg := range images {
		path := imgArg.ImagePath
		if path == "" {
			path = imgArg.PathAlias
		}
		path = strings.TrimSpace(path)
		if path == "" {
			return nil, fmt.Errorf("reference image path cannot be empty")
		}

		var data []byte
		var mimeType string
		var ext string

		if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
			fmt.Fprintf(os.Stderr, "Downloading remote reference image: %s...\n", path)
			var err error
			data, err = downloadImage(path)
			if err != nil {
				return nil, fmt.Errorf("failed to download remote reference image %s: %w", path, err)
			}
			mimeType = "image/jpeg"
			if strings.Contains(strings.ToLower(path), ".png") {
				mimeType = "image/png"
			} else if strings.Contains(strings.ToLower(path), ".webp") {
				mimeType = "image/webp"
			}
		} else {
			resolved, err := resolveSafePath(path)
			if err != nil {
				return nil, err
			}
			if _, err := os.Stat(resolved); os.IsNotExist(err) {
				// Try finding file by its basename
				basename := filepath.Base(path)
				fmt.Fprintf(os.Stderr, "Reference image not found at %s. Searching for %s in system...\n", resolved, basename)
				foundPath := findFileInSystem(basename)
				if foundPath != "" {
					fmt.Fprintf(os.Stderr, "✓ Found reference image at: %s\n", foundPath)
					resolved = foundPath
				} else {
					return nil, fmt.Errorf("reference image not found: %s", resolved)
				}
			}
			data, err = os.ReadFile(resolved)
			if err != nil {
				return nil, fmt.Errorf("failed to read reference image %s: %w", resolved, err)
			}
			ext = strings.ToLower(filepath.Ext(resolved))
			mimeType = "image/jpeg"
			if ext == ".png" {
				mimeType = "image/png"
			} else if ext == ".webp" {
				mimeType = "image/webp"
			}
		}

		refTypeStr := imgArg.ReferenceType
		if refTypeStr == "" {
			refTypeStr = imgArg.TypeAlias
		}
		refType := genai.VideoGenerationReferenceTypeAsset
		if strings.ToUpper(refTypeStr) == "STYLE" {
			refType = genai.VideoGenerationReferenceTypeStyle
		}

		refImages = append(refImages, &genai.VideoGenerationReferenceImage{
			Image: &genai.Image{
				ImageBytes: data,
				MIMEType:   mimeType,
			},
			ReferenceType: refType,
		})
	}
	return refImages, nil
}

func resolveVideo(ctx context.Context, client *genai.Client, videoURI, videoPath string) (*genai.Video, error) {
	if videoURI != "" {
		return &genai.Video{
			URI: videoURI,
		}, nil
	}
	if videoPath != "" {
		resolved, err := resolveSafePath(videoPath)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(resolved); os.IsNotExist(err) {
			return nil, fmt.Errorf("extension video file not found: %s", resolved)
		}

		mimeType := "video/mp4"
		ext := strings.ToLower(filepath.Ext(resolved))
		if ext == ".mov" {
			mimeType = "video/quicktime"
		} else if ext == ".avi" {
			mimeType = "video/x-msvideo"
		} else if ext == ".webm" {
			mimeType = "video/webm"
		}

		fmt.Fprintf(os.Stderr, "Uploading video file to Gemini Files API: %s (%s)...\n", resolved, mimeType)
		file, err := client.Files.UploadFromPath(ctx, resolved, &genai.UploadFileConfig{MIMEType: mimeType})
		if err != nil {
			return nil, fmt.Errorf("failed to upload video to Gemini Files API: %w", err)
		}

		// Wait for file to be processed if state is PROCESSING
		for file.State == genai.FileStateProcessing {
			fmt.Fprintf(os.Stderr, "File is processing, waiting 2 seconds...\n")
			time.Sleep(2 * time.Second)
			file, err = client.Files.Get(ctx, file.Name, nil)
			if err != nil {
				return nil, fmt.Errorf("failed to check file processing status: %w", err)
			}
		}

		if file.State == genai.FileStateFailed {
			return nil, fmt.Errorf("uploaded file state is FAILED: %v", file.Error)
		}

		fmt.Fprintf(os.Stderr, "Successfully uploaded video file. URI: %s\n", file.URI)

		return &genai.Video{
			URI:      file.URI,
			MIMEType: mimeType,
		}, nil
	}
	return nil, nil
}

func generateVideoHelper(ctx context.Context, client *genai.Client, model string, source *genai.GenerateVideosSource, config *genai.GenerateVideosConfig, refImages []*genai.VideoGenerationReferenceImage) (*VideoGenerationResponse, error) {
	startTime := time.Now()
	fmt.Fprintf(os.Stderr, "Starting video generation. Model: %s, Prompt: %s\n", model, source.Prompt)

	if config == nil {
		config = &genai.GenerateVideosConfig{}
	}
	// Developer API (genai.BackendGeminiAPI) does not support the generateAudio or FPS parameters.
	// Even if set to false, sending it causes API errors. Always omit them.
	config.GenerateAudio = nil
	config.FPS = nil

	if len(refImages) > 0 {
		config.ReferenceImages = refImages
	}

	operation, err := client.Models.GenerateVideosFromSource(ctx, model, source, config)
	if err != nil {
		return nil, fmt.Errorf("generation request failed: %w", err)
	}

	// Poll for completion
	maxPollTime := 15 * time.Minute
	pollInterval := 15 * time.Second

	for !operation.Done {
		if time.Since(startTime) > maxPollTime {
			return nil, fmt.Errorf("video generation timed out after %v", maxPollTime)
		}
		fmt.Fprintf(os.Stderr, "Still generating... Elapsed: %.1fs\n", time.Since(startTime).Seconds())
		time.Sleep(pollInterval)

		operation, err = client.Operations.GetVideosOperation(ctx, operation, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to poll operation status: %w", err)
		}
	}

	if operation.Response == nil || len(operation.Response.GeneratedVideos) == 0 {
		return nil, fmt.Errorf("video generation completed but returned empty results")
	}

	generatedVideo := operation.Response.GeneratedVideos[0]

	// Save file with timestamped name
	timestamp := time.Now().Format("20060102_150405")
	filename := fmt.Sprintf("veo3_video_%s.mp4", timestamp)
	savePath := filepath.Join(outputDir, filename)

	fmt.Fprintf(os.Stderr, "Downloading generated video from %s...\n", generatedVideo.Video.URI)
	data, err := client.Files.Download(ctx, genai.NewDownloadURIFromGeneratedVideo(generatedVideo), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to download video: %w", err)
	}

	if err := os.WriteFile(savePath, data, 0644); err != nil {
		return nil, fmt.Errorf("failed to save video to disk at %s: %w", savePath, err)
	}

	fileSize := int64(len(data))
	genTime := time.Since(startTime).Seconds()
	fmt.Fprintf(os.Stderr, "Successfully generated and saved video to %s (%d bytes) in %.1fs\n", savePath, fileSize, genTime)

	var negPrompt *string
	if config.NegativePrompt != "" {
		negPrompt = &config.NegativePrompt
	}

	aspectRatio := "16:9"
	if config.AspectRatio != "" {
		aspectRatio = config.AspectRatio
	}

	return &VideoGenerationResponse{
		VideoPath:      savePath,
		Filename:       filename,
		Model:          model,
		Prompt:         source.Prompt,
		NegativePrompt: negPrompt,
		GenerationTime: genTime,
		FileSize:       fileSize,
		AspectRatio:    aspectRatio,
		VideoURI:       generatedVideo.Video.URI,
	}, nil
}

// OmniVideoOptions configures video generation for Gemini Omni 1.2 Flash via the Interactions API.
type OmniVideoOptions struct {
	AspectRatio           string
	Resolution            string
	DurationSeconds       *int32
	NegativePrompt        string
	Task                  string
	PreviousInteractionID string
	MaxDuration           int32
}

func extractGeminiFileID(rawURI string) string {
	pathPart := rawURI
	if u, err := url.Parse(rawURI); err == nil && u.Path != "" {
		pathPart = u.Path
	}
	if idx := strings.Index(pathPart, "files/"); idx != -1 {
		rest := pathPart[idx+len("files/"):]
		if cut := strings.IndexAny(rest, "/:?#"); cut != -1 {
			rest = rest[:cut]
		}
		return rest
	}
	trimmed := strings.TrimSuffix(pathPart, "/")
	parts := strings.Split(trimmed, "/")
	last := parts[len(parts)-1]
	if cut := strings.IndexAny(last, ":?#"); cut != -1 {
		last = last[:cut]
	}
	return last
}
func isOmniModel(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(lower, "omni")
}

func uploadImageForOmni(ctx context.Context, client *genai.Client, imgBytes []byte, mimeType string) (interactions.Content, error) {
	if mimeType == "" {
		mimeType = "image/png"
	}
	fmt.Fprintf(os.Stderr, "Uploading image (%d bytes, %s) to Gemini Files API...\n", len(imgBytes), mimeType)
	file, err := client.Files.Upload(ctx, bytes.NewReader(imgBytes), &genai.UploadFileConfig{
		MIMEType: mimeType,
	})
	if err != nil {
		return interactions.Content{}, fmt.Errorf("failed to upload image to Gemini Files API: %w", err)
	}

	for file.State == genai.FileStateProcessing {
		time.Sleep(2 * time.Second)
		file, err = client.Files.Get(ctx, file.Name, nil)
		if err != nil {
			return interactions.Content{}, fmt.Errorf("failed to check uploaded image status: %w", err)
		}
	}
	if file.State == genai.FileStateFailed {
		return interactions.Content{}, fmt.Errorf("uploaded image processing failed: %v", file.Error)
	}
	fmt.Fprintf(os.Stderr, "Uploaded image active: %s\n", file.URI)

	return interactions.NewContent(interactions.ImageContent{
		URI:      genai.Ptr(file.URI),
		MimeType: interactions.ImageContentMimeType(mimeType).ToPointer(),
	}), nil
}

func appendReferenceImageContents(ctx context.Context, client *genai.Client, contents []interactions.Content, refImages []*genai.VideoGenerationReferenceImage) ([]interactions.Content, error) {
	for _, ref := range refImages {
		if ref == nil || ref.Image == nil || len(ref.Image.ImageBytes) == 0 {
			continue
		}
		c, err := uploadImageForOmni(ctx, client, ref.Image.ImageBytes, ref.Image.MIMEType)
		if err != nil {
			return nil, err
		}
		contents = append(contents, c)
	}
	return contents, nil
}

func formatOmniPrompt(prompt, negativePrompt string) string {
	trimmedNeg := strings.TrimSpace(negativePrompt)
	if trimmedNeg == "" {
		return prompt
	}
	return fmt.Sprintf("%s\nAvoid: %s", prompt, trimmedNeg)
}

func generateOmniFromRefs(ctx context.Context, client *genai.Client, model, prompt string, refImages []*genai.VideoGenerationReferenceImage, opts OmniVideoOptions) (*VideoGenerationResponse, error) {
	var contents []interactions.Content
	var err error
	contents, err = appendReferenceImageContents(ctx, client, contents, refImages)
	if err != nil {
		return nil, err
	}
	promptText := formatOmniPrompt(prompt, opts.NegativePrompt)
	if len(refImages) > 0 && !strings.Contains(strings.ToLower(promptText), "reference") {
		promptText = fmt.Sprintf("%s Use the given image(s) as subject/style references rather than literal starting frames.", promptText)
	}
	contents = append(contents, interactions.NewContent(interactions.TextContent{
		Text: promptText,
	}))
	return generateOmniVideoHelper(ctx, client, model, contents, prompt, opts)
}

func generateOmniFromFirstFrame(ctx context.Context, client *genai.Client, model, prompt string, imageBytes []byte, mimeType string) (*VideoGenerationResponse, error) {
	imgContent, err := uploadImageForOmni(ctx, client, imageBytes, mimeType)
	if err != nil {
		return nil, err
	}
	promptText := prompt
	lower := strings.ToLower(promptText)
	if !strings.Contains(lower, "starting frame") && !strings.Contains(lower, "first frame") {
		promptText = fmt.Sprintf("%s Use this image as the starting frame.", promptText)
	}
	contents := []interactions.Content{
		imgContent,
		interactions.NewContent(interactions.TextContent{
			Text: promptText,
		}),
	}
	return generateOmniVideoHelper(ctx, client, model, contents, prompt, OmniVideoOptions{
		Task: string(interactions.TaskImageToVideo),
	})
}

func generateOmniExtend(ctx context.Context, client *genai.Client, model, prompt string, video *genai.Video, refImages []*genai.VideoGenerationReferenceImage, opts OmniVideoOptions) (*VideoGenerationResponse, error) {
	var contents []interactions.Content
	if opts.PreviousInteractionID == "" && video != nil && video.URI != "" {
		contents = append(contents, interactions.NewContent(interactions.VideoContent{
			URI: genai.Ptr(video.URI),
		}))
	}
	var err error
	contents, err = appendReferenceImageContents(ctx, client, contents, refImages)
	if err != nil {
		return nil, err
	}

	promptText := formatOmniPrompt(prompt, opts.NegativePrompt)
	lower := strings.ToLower(promptText)
	if !strings.Contains(lower, "extend") && !strings.Contains(lower, "continue") {
		promptText = fmt.Sprintf("Extend this video. %s", promptText)
	}
	contents = append(contents, interactions.NewContent(interactions.TextContent{
		Text: promptText,
	}))
	opts.MaxDuration = 10
	return generateOmniVideoHelper(ctx, client, model, contents, prompt, opts)
}

func generateOmniVideoHelper(ctx context.Context, client *genai.Client, model string, contents []interactions.Content, promptDisplay string, opts OmniVideoOptions) (*VideoGenerationResponse, error) {
	startTime := time.Now()
	fmt.Fprintf(os.Stderr, "Starting Omni video generation via Interactions API. Model: %s, Prompt: %s\n", model, promptDisplay)

	videoFormat := interactions.VideoResponseFormat{
		Delivery: interactions.VideoResponseFormatDeliveryURI.ToPointer(),
	}
	if opts.AspectRatio != "" {
		videoFormat.AspectRatio = interactions.VideoResponseFormatAspectRatio(opts.AspectRatio).ToPointer()
	}
	if opts.Resolution != "" {
		resLower := strings.ToLower(strings.TrimSpace(opts.Resolution))
		videoFormat.Resolution = interactions.Resolution(resLower).ToPointer()
	}
	if opts.DurationSeconds != nil {
		d := *opts.DurationSeconds
		maxDur := opts.MaxDuration
		if maxDur <= 0 {
			maxDur = 15
		}
		if d < 3 {
			d = 3
		} else if d > maxDur {
			d = maxDur
		}
		videoFormat.Duration = genai.Ptr(fmt.Sprintf("%ds", d))
	}

	reqBody := interactions.CreateModelInteraction{
		Model: interactions.Model(model),
		Input: genai.Ptr(interactions.NewInteractionsInput(contents)),
		ResponseFormat: genai.Ptr(interactions.NewCreateModelInteractionResponseFormat(
			interactions.NewResponseFormat(videoFormat),
		)),
	}
	if opts.Task != "" && opts.PreviousInteractionID == "" {
		reqBody.GenerationConfig = &interactions.GenerationConfig{
			VideoConfig: &interactions.VideoConfig{
				Task: interactions.Task(opts.Task).ToPointer(),
			},
		}
	}
	if opts.PreviousInteractionID != "" {
		reqBody.PreviousInteractionID = genai.Ptr(opts.PreviousInteractionID)
	}

	res, err := client.Interactions.Create(ctx, operations.CreateInteractionRequest{
		APIVersion: genai.Ptr("v1beta"),
		Body:       operations.NewCreateInteractionRequestBody(reqBody),
	})
	if err != nil {
		return nil, fmt.Errorf("omni generation request failed: %w", err)
	}
	if res == nil || res.Interaction == nil {
		return nil, fmt.Errorf("omni generation returned an empty interaction response")
	}
	interaction := res.Interaction
	maxPollTime := 15 * time.Minute
	for interaction.Status == interactions.InteractionStatusInProgress && interaction.ID != nil {
		if time.Since(startTime) > maxPollTime {
			return nil, fmt.Errorf("omni interaction polling timed out after %v", maxPollTime)
		}
		fmt.Fprintf(os.Stderr, "Omni interaction %s in progress... Elapsed: %.1fs\n", *interaction.ID, time.Since(startTime).Seconds())
		time.Sleep(5 * time.Second)
		pollRes, pollErr := client.Interactions.Get(ctx, operations.GetInteractionByIDRequest{
			APIVersion: genai.Ptr("v1beta"),
			ID:         *interaction.ID,
		})
		if pollErr != nil {
			return nil, fmt.Errorf("failed to poll Omni interaction status: %w", pollErr)
		}
		if pollRes != nil && pollRes.Interaction != nil {
			interaction = pollRes.Interaction
		}
	}

	if len(interaction.Errors) > 0 {
		return nil, fmt.Errorf("omni generation returned errors: %v", interaction.Errors)
	}
	if interaction.OutputVideo == nil {
		extra := ""
		if interaction.OutputText != nil && *interaction.OutputText != "" {
			extra = fmt.Sprintf(" (output_text: %s)", *interaction.OutputText)
		}
		return nil, fmt.Errorf("omni generation completed without video output%s", extra)
	}

	var data []byte
	var videoURI string

	if interaction.OutputVideo.Data != nil && *interaction.OutputVideo.Data != "" {
		data, err = base64.StdEncoding.DecodeString(*interaction.OutputVideo.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to decode base64 video data: %w", err)
		}
	} else if interaction.OutputVideo.URI != nil && *interaction.OutputVideo.URI != "" {
		videoURI = *interaction.OutputVideo.URI
		fileName := extractGeminiFileID(videoURI)

		fmt.Fprintf(os.Stderr, "Waiting for Omni video file %s to become ACTIVE...\n", fileName)
		var fileInfo *genai.File
		for {
			if time.Since(startTime) > maxPollTime {
				return nil, fmt.Errorf("omni video file polling timed out after %v", maxPollTime)
			}
			fileInfo, err = client.Files.Get(ctx, "files/"+fileName, nil)
			if err != nil {
				return nil, fmt.Errorf("failed to poll Omni video file status: %w", err)
			}
			if fileInfo.State == genai.FileStateActive {
				break
			}
			if fileInfo.State == genai.FileStateFailed {
				return nil, fmt.Errorf("omni video file processing failed: %v", fileInfo.Error)
			}
			time.Sleep(5 * time.Second)
		}

		fmt.Fprintf(os.Stderr, "Downloading Omni video from %s...\n", videoURI)
		data, err = client.Files.Download(ctx, genai.NewDownloadURIFromFile(fileInfo), nil)
		if err != nil {
			return nil, fmt.Errorf("failed to download Omni video: %w", err)
		}
	} else {
		return nil, fmt.Errorf("omni output_video contained neither data nor uri")
	}

	timestamp := time.Now().Format("20060102_150405")
	filename := fmt.Sprintf("omni_video_%s.mp4", timestamp)
	savePath := filepath.Join(outputDir, filename)

	if err := os.WriteFile(savePath, data, 0644); err != nil {
		return nil, fmt.Errorf("failed to save video to disk at %s: %w", savePath, err)
	}

	fileSize := int64(len(data))
	genTime := time.Since(startTime).Seconds()
	fmt.Fprintf(os.Stderr, "Successfully generated and saved Omni video to %s (%d bytes) in %.1fs\n", savePath, fileSize, genTime)

	var negPrompt *string
	if opts.NegativePrompt != "" {
		negPrompt = &opts.NegativePrompt
	}

	aspectRatio := "16:9"
	if opts.AspectRatio != "" {
		aspectRatio = opts.AspectRatio
	}

	var interactionID string
	if interaction.ID != nil {
		interactionID = *interaction.ID
	}

	return &VideoGenerationResponse{
		VideoPath:      savePath,
		Filename:       filename,
		Model:          model,
		Prompt:         promptDisplay,
		NegativePrompt: negPrompt,
		GenerationTime: genTime,
		FileSize:       fileSize,
		AspectRatio:    aspectRatio,
		VideoURI:       videoURI,
		InteractionID:  interactionID,
	}, nil
}

func listVideosHelper() (*VideoListResponse, error) {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read output directory: %w", err)
	}

	var list []VideoFileInfo
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext == ".mp4" || ext == ".mov" || ext == ".avi" || ext == ".mkv" {
			info, err := entry.Info()
			if err != nil {
				continue
			}
			fullPath := filepath.Join(outputDir, entry.Name())
			list = append(list, VideoFileInfo{
				Filename: entry.Name(),
				Path:     fullPath,
				Size:     info.Size(),
				SizeMB:   float64(info.Size()) / 1024.0 / 1024.0,
				Created:  info.ModTime().Format(time.RFC3339),
				Modified: info.ModTime().Format(time.RFC3339),
			})
		}
	}

	return &VideoListResponse{
		Videos:     list,
		TotalCount: len(list),
		OutputDir:  outputDir,
	}, nil
}

func getVideoInfoHelper(fullPath string) (*VideoInfoResponse, error) {
	info, err := os.Stat(fullPath)
	if err != nil {
		return nil, fmt.Errorf("video file not found: %w", err)
	}

	return &VideoInfoResponse{
		Filename: info.Name(),
		Path:     fullPath,
		Size:     info.Size(),
		Created:  info.ModTime().Format(time.RFC3339),
		Modified: info.ModTime().Format(time.RFC3339),
	}, nil
}

func truncateErrorText(msg string, maxLen int) string {
	if len(msg) <= maxLen {
		return msg
	}
	return msg[:maxLen] + "... [truncated]"
}

func formatJSONResult(res any, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		errMsg := truncateErrorText(err.Error(), 4000)
		fmt.Fprintf(os.Stderr, "Tool error: %s\n", errMsg)
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{
				&mcp.TextContent{Text: errMsg},
			},
		}, nil, nil
	}

	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Error marshaling response: %v", err)},
			},
		}, nil, nil
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(data)},
		},
	}, nil, nil
}

func parseModelAndPrompt(prompt string) (string, string) {
	lowerPrompt := strings.ToLower(prompt)

	type modelMapping struct {
		patterns []string
		model    string
	}

	mappings := []modelMapping{
		{
			patterns: []string{"gemini-omni-1.2-flash", "omni-1.2-flash", "omni 1.2 flash", "omni flash", "omni-1.2", "omni 1.2"},
			model:    "gemini-omni-1.2-flash",
		},
		{
			patterns: []string{"gemini-omni-1.1-flash", "omni-1.1-flash", "omni 1.1 flash"},
			model:    "gemini-omni-1.2-flash",
		},
		{
			patterns: []string{"veo-3.1-lite-generate-preview", "veo-3.1-lite", "veo 3.1 lite", "veo3.1 lite", "veo3.1-lite"},
			model:    "veo-3.1-lite-generate-preview",
		},
		{
			patterns: []string{"veo-3.1-fast-generate-preview", "veo-3.1-fast", "veo 3.1 fast", "veo3.1 fast", "veo3.1-fast"},
			model:    "veo-3.1-fast-generate-preview",
		},
		{
			patterns: []string{"veo-3.1-generate-preview", "veo-3.1-standard", "veo-3.1", "veo 3.1 standard", "veo 3.1", "veo3.1 standard", "veo3.1"},
			model:    "veo-3.1-generate-preview",
		},
		{
			patterns: []string{"veo-2.0-generate-001", "veo-2.0", "veo-2", "veo 2.0", "veo 2", "veo2"},
			model:    "veo-2.0-generate-001",
		},
	}

	for _, mapping := range mappings {
		for _, pattern := range mapping.patterns {
			prefixes := []string{
				"using model " + pattern,
				"with model " + pattern,
				"model " + pattern,
				"using " + pattern,
				"with " + pattern,
				"via " + pattern,
				pattern,
			}
			for _, prefix := range prefixes {
				idx := strings.Index(lowerPrompt, prefix)
				if idx != -1 {
					detectedModel := mapping.model
					start := prompt[:idx]
					end := prompt[idx+len(prefix):]
					newPrompt := strings.TrimSpace(start + " " + end)
					for strings.Contains(newPrompt, "  ") {
						newPrompt = strings.ReplaceAll(newPrompt, "  ", " ")
					}
					newPrompt = strings.Trim(newPrompt, " ,.;")
					return newPrompt, detectedModel
				}
			}
		}
	}

	// Fallback to generic pattern detection: "model <any-model>" or "using model <any-model>"
	words := strings.Fields(prompt)
	for i, word := range words {
		lowerWord := strings.ToLower(word)
		if lowerWord == "model" && i+1 < len(words) {
			nextWord := words[i+1]
			cleanModel := strings.Trim(nextWord, " ,.;()'\"")
			if strings.Contains(cleanModel, "gemini-omni-") || strings.Contains(cleanModel, "veo-") || strings.Contains(cleanModel, "generate") {
				var remaining []string
				remaining = append(remaining, words[:i]...)
				remaining = append(remaining, words[i+2:]...)
				newPrompt := strings.Join(remaining, " ")
				return newPrompt, cleanModel
			}
		}
	}

	return prompt, ""
}

func getDefaultModel() string {
	if m := os.Getenv("VEO_DEFAULT_MODEL"); m != "" {
		return m
	}
	return "gemini-omni-1.2-flash"
}

func combineVideosFFmpeg(paths []string) (string, error) {
	if len(paths) == 0 {
		return "", fmt.Errorf("no paths to combine")
	}
	if len(paths) == 1 {
		return paths[0], nil
	}

	// Check if ffmpeg is in PATH
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", fmt.Errorf("ffmpeg not found in PATH")
	}

	// Create temp file for concat demuxer
	tmpFile, err := os.CreateTemp("", "veo_concat_*.txt")
	if err != nil {
		return "", fmt.Errorf("failed to create temp concat file: %w", err)
	}
	defer os.Remove(tmpFile.Name())

	for _, path := range paths {
		absPath, err := filepath.Abs(path)
		if err != nil {
			tmpFile.Close()
			return "", fmt.Errorf("failed to get absolute path for %s: %w", path, err)
		}
		// Escape single quotes for ffmpeg
		escapedPath := strings.ReplaceAll(absPath, "'", "'\\''")
		_, err = fmt.Fprintf(tmpFile, "file '%s'\n", escapedPath)
		if err != nil {
			tmpFile.Close()
			return "", fmt.Errorf("failed to write to temp file: %w", err)
		}
	}
	tmpFile.Close()

	// Generate a unique output file name in the same directory as the segments
	targetDir := outputDir
	if len(paths) > 0 {
		if dir, err := filepath.Abs(filepath.Dir(paths[0])); err == nil {
			targetDir = dir
		}
	}
	timestamp := time.Now().Format("20060102_150405")
	outputFilename := fmt.Sprintf("veo3_combined_%s.mp4", timestamp)
	outputPath := filepath.Join(targetDir, outputFilename)

	// Run ffmpeg
	cmd := exec.Command(ffmpegPath, "-y", "-f", "concat", "-safe", "0", "-i", tmpFile.Name(), "-c", "copy", outputPath)
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("ffmpeg command failed: %w", err)
	}

	return outputPath, nil
}
