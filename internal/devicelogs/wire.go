package devicelogs

import (
	"errors"
	"fmt"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
)

// EncodeRequest renders validated parameters as the typed request the agent
// receives.
func EncodeRequest(params *Params) (*pb.DeviceLogRequest, error) {
	if params == nil {
		return nil, errors.New("log parameters are absent")
	}
	if params.TailLines < 0 {
		return nil, fmt.Errorf("member %q may not be negative", "tail_lines")
	}
	if params.MaxLines < 0 {
		return nil, fmt.Errorf("member %q may not be negative", "max_lines")
	}
	if params.LineOffset != nil {
		if *params.LineOffset < 0 {
			return nil, fmt.Errorf("member %q may not be negative", "line_offset")
		}
		if params.Follow {
			return nil, fmt.Errorf("member %q may not be combined with %q", "line_offset", "follow")
		}
	}

	out := &pb.DeviceLogRequest{Follow: params.Follow}
	if params.TailLines > 0 {
		out.TailLines = &params.TailLines
	}
	if params.MaxLines > 0 {
		out.MaxLines = &params.MaxLines
	}
	if params.LineOffset != nil {
		offset := *params.LineOffset
		out.LineOffset = &offset
	}

	switch params.Source {
	case SourceJournal:
		journal := params.Journal
		if journal == nil {
			return nil, errors.New("journal parameters are absent")
		}
		if len(journal.Units) > MaxUnits {
			return nil, fmt.Errorf("member %q carries more than %d patterns", "units", MaxUnits)
		}
		if journal.SinceSeconds < 0 {
			return nil, fmt.Errorf("member %q may not be negative", "since_seconds")
		}
		if journal.SinceSeconds > 0 && journal.SinceTime != nil {
			return nil, errors.New("a journal read states at most one lower bound")
		}
		encoded := &pb.JournalLogParams{
			Units:    journal.Units,
			Priority: journal.Priority,
			Boot:     journal.Boot,
		}
		switch {
		case journal.SinceSeconds > 0:
			encoded.Since = &pb.JournalLogParams_SinceSeconds{SinceSeconds: journal.SinceSeconds}
		case journal.SinceTime != nil:
			encoded.Since = &pb.JournalLogParams_SinceTime{SinceTime: FormatTimestamp(*journal.SinceTime)}
		}
		if journal.UntilTime != nil {
			until := FormatTimestamp(*journal.UntilTime)
			encoded.UntilTime = &until
		}
		out.Source = &pb.DeviceLogRequest_Journal{Journal: encoded}
	case SourceFile:
		file := params.File
		if file == nil {
			return nil, errors.New("file parameters are absent")
		}
		if file.Path == "" {
			return nil, fmt.Errorf("member %q is required", "path")
		}
		out.Source = &pb.DeviceLogRequest_File{File: &pb.FileLogParams{Path: file.Path}}
	default:
		return nil, fmt.Errorf("the request names no known log source: %q", Trim(params.Source))
	}
	return out, nil
}

// DecodeRequest reads the typed request on the device. It repeats the bounds
// the requester already applied, because a message that arrived over the
// network is not evidence that anything validated it.
func DecodeRequest(req *pb.DeviceLogRequest) (*Params, error) {
	if req == nil {
		return nil, errors.New("log request is absent")
	}
	params := &Params{Follow: req.GetFollow()}

	if req.TailLines != nil {
		if *req.TailLines < 1 {
			return nil, fmt.Errorf("member %q must be at least 1", "tail_lines")
		}
		params.TailLines = *req.TailLines
	}
	if req.MaxLines != nil {
		if *req.MaxLines < 1 {
			return nil, fmt.Errorf("member %q must be at least 1", "max_lines")
		}
		params.MaxLines = *req.MaxLines
	}
	if req.LineOffset != nil {
		if *req.LineOffset < 0 {
			return nil, fmt.Errorf("member %q may not be negative", "line_offset")
		}
		if params.Follow {
			return nil, fmt.Errorf("member %q may not be combined with %q", "line_offset", "follow")
		}
		offset := *req.LineOffset
		params.LineOffset = &offset
	}

	switch source := req.GetSource().(type) {
	case *pb.DeviceLogRequest_Journal:
		journal := source.Journal
		if journal == nil {
			return nil, errors.New("journal parameters are absent")
		}
		if len(journal.GetUnits()) > MaxUnits {
			return nil, fmt.Errorf("member %q carries more than %d patterns", "units", MaxUnits)
		}
		decoded := &JournalParams{
			Units:    journal.GetUnits(),
			Priority: journal.GetPriority(),
			Boot:     journal.GetBoot(),
		}
		switch since := journal.GetSince().(type) {
		case *pb.JournalLogParams_SinceSeconds:
			if since.SinceSeconds < 1 {
				return nil, fmt.Errorf("member %q must be at least 1", "since_seconds")
			}
			decoded.SinceSeconds = since.SinceSeconds
		case *pb.JournalLogParams_SinceTime:
			t, err := ParseTimestamp("since_time", since.SinceTime)
			if err != nil {
				return nil, err
			}
			decoded.SinceTime = &t
		}
		if journal.UntilTime != nil {
			t, err := ParseTimestamp("until_time", *journal.UntilTime)
			if err != nil {
				return nil, err
			}
			decoded.UntilTime = &t
		}
		params.Source = SourceJournal
		params.Journal = decoded
	case *pb.DeviceLogRequest_File:
		file := source.File
		if file == nil {
			return nil, errors.New("file parameters are absent")
		}
		if file.GetPath() == "" {
			return nil, fmt.Errorf("member %q is required", "path")
		}
		params.Source = SourceFile
		params.File = &FileParams{Path: file.GetPath()}
	default:
		return nil, errors.New("the request names no log source")
	}
	return params, nil
}

// EncodeResponse renders one content payload. Content is always written, even
// when empty, because an empty retrieval is a legitimate result.
func EncodeResponse(payload Payload) *pb.DeviceLogContent {
	content := payload.Content
	return &pb.DeviceLogContent{
		Content:         &content,
		BacklogComplete: payload.BacklogComplete,
		Truncated:       payload.Truncated,
		Rotated:         payload.Rotated,
	}
}

// DecodeResponse reads one content payload. Content must be present: an empty
// string is legitimate and an absent one is a malformed message.
func DecodeResponse(resp *pb.DeviceLogContent) (Payload, error) {
	if resp == nil {
		return Payload{}, errors.New("log content is absent")
	}
	if resp.Content == nil {
		return Payload{}, fmt.Errorf("member %q is required", "content")
	}
	return Payload{
		Content:         resp.GetContent(),
		BacklogComplete: resp.GetBacklogComplete(),
		Truncated:       resp.GetTruncated(),
		Rotated:         resp.GetRotated(),
	}, nil
}

// resultCodeByProto maps each wire outcome to its transport-neutral name. The
// zero value is absent: a device that reported nothing has not reported an
// outcome.
var resultCodeByProto = map[pb.DeviceLogResultCode]ResultCode{
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK:                      ResultOK,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_CANCELLED:               ResultCancelled,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_METHOD_NOT_SUPPORTED:    ResultMethodNotSupported,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED:        ResultRetrievalFailed,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_FOUND:        ResultSourceNotFound,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_BOOT_UNAVAILABLE:        ResultBootUnavailable,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_DEVICE_TIMEOUT:          ResultDeviceTimeout,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RESPONSE_TOO_LARGE:      ResultResponseTooLarge,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_PERMITTED:    ResultSourceNotPermitted,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_REGULAR_FILE: ResultSourceNotRegularFile,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_TEXT_ENCODED: ResultSourceNotTextEncoded,
	pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_READABLE:     ResultSourceNotReadable,
}

// DecodeResultCode names a wire outcome. An outcome this release does not
// recognise decodes to the zero value, which callers report as a failure
// rather than guessing at its meaning.
func DecodeResultCode(code pb.DeviceLogResultCode) ResultCode {
	return resultCodeByProto[code]
}
