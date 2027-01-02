// Copyright 2020 Akiomi Kamakura
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/akiomik/vimeo-dl/config"
	"github.com/akiomik/vimeo-dl/internal/vimeo"
	"github.com/spf13/cobra"
)

// defaultJobs fills a typical connection without asking much of the server.
const defaultJobs = 4

func newRootCommand() *cobra.Command {
	options := downloadOptions{RequestTimeout: new(time.Duration)}
	command := &cobra.Command{
		Use:     "vimeo-dl [flags] URL",
		Short:   "vimeo-dl " + config.Version,
		Version: config.Version,
		Args:    cobra.MaximumNArgs(1),
		// Execute prints errors once, without the usage text.
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				if cmd.Flags().Changed("input") {
					return errors.New("pass the manifest URL as an argument or with --input, not both")
				}
				options.Input = args[0]
			}
			if options.Input == "" {
				return errors.New("a manifest URL is required; see vimeo-dl --help")
			}
			options.Messages = cmd.ErrOrStderr()
			return runDownloadContext(cmd.Context(), options)
		},
	}
	flags := command.Flags()
	flags.StringVarP(&options.Input, "input", "i", "", "url for master.json or playlist.json (same as the URL argument)")
	flags.StringVar(&options.UserAgent, "user-agent", "", "user-agent for request")
	flags.StringVar(&options.VideoID, "video-id", "", "video id")
	flags.StringVar(&options.AudioID, "audio-id", "", "audio id")
	flags.StringVarP(&options.OutputFilename, "output-file-name", "o", "", "output file name")
	flags.IntVarP(&options.Jobs, "jobs", "j", defaultJobs, "number of media requests to run at the same time")
	flags.DurationVar(options.RequestTimeout, "request-timeout", vimeo.DefaultRequestTimeout, "maximum duration of each HTTP request (0 disables)")
	flags.BoolVar(&options.Combine, "combine", false, "combine video and audio into a single mp4")
	flags.String("ffmpeg-path", "", "")
	// It fails only for a name that is not a flag.
	_ = flags.MarkDeprecated("ffmpeg-path", "ffmpeg is no longer used")
	return command
}

func Execute() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newRootCommand().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
