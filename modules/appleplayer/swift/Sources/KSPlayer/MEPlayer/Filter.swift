//
//  Filter.swift
//  KSPlayer
//
//  Created by kintan on 2021/8/7.
//

import Foundation
import Libavfilter
import Libavutil

class MEFilter {
    private var graph: UnsafeMutablePointer<AVFilterGraph>?
    private var bufferSrcContext: UnsafeMutablePointer<AVFilterContext>?
    private var bufferSinkContext: UnsafeMutablePointer<AVFilterContext>?
    private var filters: String?
    let timebase: Timebase
    private let isAudio: Bool
    private let options: KSOptions
    /// `params.ch_layout` is an owned deep copy, released by
    /// `uninitParams()`; struct-assigning an AVChannelLayout aliases its
    /// CUSTOM map and either double-frees it or reads freed memory.
    private var params = AVBufferSrcParameters()
    private let nominalFrameRate: Float
    deinit {
        flush()
    }

    public init(timebase: Timebase, isAudio: Bool, nominalFrameRate: Float, options: KSOptions) {
        self.options = options
        self.timebase = timebase
        self.isAudio = isAudio
        self.nominalFrameRate = nominalFrameRate
    }

    /// Releases the owned channel layout and every other reference held in
    /// `params`. `params` is reset to a zeroed struct afterwards, so a second
    /// call is a no-op rather than a double free.
    private func uninitParams(_ parameters: inout AVBufferSrcParameters) {
        av_buffer_unref(&parameters.hw_frames_ctx)
        av_channel_layout_uninit(&parameters.ch_layout)
    }

    private func setup(filters: String, params: inout AVBufferSrcParameters) -> Bool {
        graph?.pointee.opaque = nil
        avfilter_graph_free(&graph)
        bufferSrcContext = nil
        bufferSinkContext = nil
        guard let graph = avfilter_graph_alloc() else { return false }
        self.graph = graph
        graph.pointee.opaque = Unmanaged.passUnretained(options).toOpaque()
        // parse2 allocates both output lists, including on partial parses.
        var inputs: UnsafeMutablePointer<AVFilterInOut>?
        var outputs: UnsafeMutablePointer<AVFilterInOut>?
        defer {
            avfilter_inout_free(&inputs)
            avfilter_inout_free(&outputs)
        }
        var ret = avfilter_graph_parse2(graph, filters, &inputs, &outputs)
        guard ret >= 0, let inputs, let outputs else {
            return false
        }
        let bufferSink = avfilter_get_by_name(isAudio ? "abuffersink" : "buffersink")
        ret = avfilter_graph_create_filter(&bufferSinkContext, bufferSink, "out", nil, nil, graph)
        guard ret >= 0 else { return false }
        ret = avfilter_link(outputs.pointee.filter_ctx, UInt32(outputs.pointee.pad_idx), bufferSinkContext, 0)
        guard ret >= 0 else { return false }
        let buffer = avfilter_get_by_name(isAudio ? "abuffer" : "buffer")
        bufferSrcContext = avfilter_graph_alloc_filter(graph, buffer, "in")
        guard bufferSrcContext != nil else { return false }
        ret = av_buffersrc_parameters_set(bufferSrcContext, &params)
        guard ret >= 0 else { return false }
        ret = avfilter_init_str(bufferSrcContext, nil)
        guard ret >= 0 else { return false }
        ret = avfilter_link(bufferSrcContext, 0, inputs.pointee.filter_ctx, UInt32(inputs.pointee.pad_idx))
        guard ret >= 0 else { return false }
        if let ctx = params.hw_frames_ctx {
            let framesCtxData = UnsafeMutableRawPointer(ctx.pointee.data).bindMemory(to: AVHWFramesContext.self, capacity: 1)
            // The filter context owns (and unrefs) hw_device_ctx: give it its
            // own reference instead of borrowing the frames context's one.
            av_buffer_unref(&inputs.pointee.filter_ctx.pointee.hw_device_ctx)
            inputs.pointee.filter_ctx.pointee.hw_device_ctx = av_buffer_ref(framesCtxData.pointee.device_ref)
//                    outputs.pointee.filter_ctx.pointee.hw_device_ctx = framesCtxData.pointee.device_ref
//                    bufferSrcContext?.pointee.hw_device_ctx = framesCtxData.pointee.device_ref
//                    bufferSinkContext?.pointee.hw_device_ctx = framesCtxData.pointee.device_ref
        }
        ret = avfilter_graph_config(graph, nil)
        guard ret >= 0 else { return false }
        return true
    }

    private func setup2(filters: String) -> Bool {
        guard let graph else {
            return false
        }
        let bufferName = isAudio ? "abuffer" : "buffer"
        let bufferSrc = avfilter_get_by_name(bufferName)
        var ret = avfilter_graph_create_filter(&bufferSrcContext, bufferSrc, "ksplayer_\(bufferName)", params.arg, nil, graph)
        av_buffersrc_parameters_set(bufferSrcContext, &params)
        let bufferSink = avfilter_get_by_name(bufferName + "sink")
        ret = avfilter_graph_create_filter(&bufferSinkContext, bufferSink, "ksplayer_\(bufferName)sink", nil, nil, graph)
        guard ret >= 0 else { return false }
        //        av_opt_set_int_list(bufferSinkContext, "pix_fmts", [AV_PIX_FMT_GRAY8, AV_PIX_FMT_NONE] AV_PIX_FMT_NONE,AV_OPT_SEARCH_CHILDREN)
        var inputs = avfilter_inout_alloc()
        var outputs = avfilter_inout_alloc()
        outputs?.pointee.name = strdup("in")
        outputs?.pointee.filter_ctx = bufferSrcContext
        outputs?.pointee.pad_idx = 0
        outputs?.pointee.next = nil
        inputs?.pointee.name = strdup("out")
        inputs?.pointee.filter_ctx = bufferSinkContext
        inputs?.pointee.pad_idx = 0
        inputs?.pointee.next = nil
        let filterNb = Int(graph.pointee.nb_filters)
        ret = avfilter_graph_parse_ptr(graph, filters, &inputs, &outputs, nil)
        guard ret >= 0 else {
            avfilter_inout_free(&inputs)
            avfilter_inout_free(&outputs)
            return false
        }
        for i in 0 ..< Int(graph.pointee.nb_filters) - filterNb {
            swap(&graph.pointee.filters[i], &graph.pointee.filters[i + filterNb])
        }
        ret = avfilter_graph_config(graph, nil)
        guard ret >= 0 else { return false }
        return true
    }

    func flush() {
        graph?.pointee.opaque = nil
        avfilter_graph_free(&graph)
        bufferSrcContext = nil
        bufferSinkContext = nil
        uninitParams(&params)
        params = AVBufferSrcParameters()
        filters = nil
    }

    public func filter(inputFrame: UnsafeMutablePointer<AVFrame>, completionHandler: (UnsafeMutablePointer<AVFrame>, Timebase?) -> Void) {
        let filters: String
        if isAudio {
            filters = options.audioFilters.joined(separator: ",")
        } else {
            filters = options.videoFilterChain(softwareFrame: inputFrame.pointee.format != AV_PIX_FMT_VIDEOTOOLBOX.rawValue)
        }
        guard !filters.isEmpty else {
            if graph != nil { flush() }
            completionHandler(inputFrame, nil)
            return
        }
        var newParams = AVBufferSrcParameters()
        newParams.format = inputFrame.pointee.format
        newParams.time_base = timebase.rational
        newParams.width = inputFrame.pointee.width
        newParams.height = inputFrame.pointee.height
        newParams.sample_aspect_ratio = inputFrame.pointee.sample_aspect_ratio
        // An undeclared frame rate (0) would make 1/0: hand FFmpeg 0/1, its
        // "unknown" rational, instead.
        newParams.frame_rate = nominalFrameRate > 0 ? av_d2q(Double(nominalFrameRate), 100_000) : AVRational(num: 0, den: 1)
        newParams.sample_rate = inputFrame.pointee.sample_rate
        // Borrow both references for comparison and take ownership before setup.
        newParams.ch_layout = inputFrame.pointee.ch_layout
        newParams.hw_frames_ctx = inputFrame.pointee.hw_frames_ctx
        if self.params != newParams || self.filters != filters {
            newParams.ch_layout = inputFrame.pointee.ch_layout.ownedCopy()
            if let ctx = inputFrame.pointee.hw_frames_ctx {
                newParams.hw_frames_ctx = av_buffer_ref(ctx)
                guard newParams.hw_frames_ctx != nil else {
                    uninitParams(&newParams)
                    flush()
                    completionHandler(inputFrame, nil)
                    return
                }
            }
            if !setup(filters: filters, params: &newParams) {
                uninitParams(&newParams)
                flush()
                completionHandler(inputFrame, nil)
                return
            }
            uninitParams(&self.params)
            self.params = newParams
            self.filters = filters
        }
        guard let bufferSrcContext, let bufferSinkContext else {
            completionHandler(inputFrame, nil)
            return
        }
        let ret = av_buffersrc_add_frame_flags(bufferSrcContext, inputFrame, 0)
        if ret < 0 {
            return
        }
        let sinkTimebase = Timebase(av_buffersink_get_time_base(bufferSinkContext))
        while av_buffersink_get_frame_flags(bufferSinkContext, inputFrame, 0) >= 0 {
            completionHandler(inputFrame, sinkTimebase)
            // 一定要加av_frame_unref，不然会内存泄漏。
            av_frame_unref(inputFrame)
        }
    }
}
