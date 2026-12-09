//
//  SubtitleDataSouce.swift
//  KSPlayer-7de52535
//
//  Created by kintan on 2018/8/7.
//
import Foundation

public class URLSubtitleInfo: KSSubtitle, SubtitleInfo {
    public var isEnabled: Bool = false {
        didSet {
            if isEnabled, parts.isEmpty {
                Task {
                    try? await parse(url: downloadURL, userAgent: userAgent)
                }
            }
        }
    }

    public private(set) var downloadURL: URL
    public var delay: TimeInterval = 0
    public private(set) var name: String
    public let subtitleID: String
    public var comment: String?
    public var userInfo: NSMutableDictionary?
    private let userAgent: String?
    public convenience init(url: URL) {
        self.init(subtitleID: url.absoluteString, name: url.lastPathComponent, url: url)
    }

    public init(subtitleID: String, name: String, url: URL, userAgent: String? = nil) {
        self.subtitleID = subtitleID
        self.name = name
        self.userAgent = userAgent
        downloadURL = url
        super.init()
        if !url.isFileURL, name.isEmpty {
            url.download(userAgent: userAgent) { [weak self] filename, tmpUrl in
                self?.storeDownload(filename: filename, temporaryURL: tmpUrl)
            }
        }
    }

    func storeDownload(filename: String, temporaryURL: URL) {
        let path = filename.replacingOccurrences(of: "\\", with: "/")
        let name = (path as NSString).lastPathComponent
        guard !name.isEmpty, name != ".", name != "..", name != "/", !name.contains("\0") else { return }

        let files = FileManager.default
        let directory = files.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        let destination = directory.appendingPathComponent(name, isDirectory: false)
        do {
            try files.createDirectory(at: directory, withIntermediateDirectories: false)
        } catch {
            return
        }
        do {
            try files.moveItem(at: temporaryURL, to: destination)
        } catch {
            try? files.removeItem(at: directory)
            return
        }
        self.name = name
        downloadURL = destination
    }
}

public protocol SubtitleDataSouce: AnyObject {
    var infos: [any SubtitleInfo] { get }
}

public protocol FileURLSubtitleDataSouce: SubtitleDataSouce {
    func searchSubtitle(fileURL: URL?) async throws
}

public protocol CacheSubtitleDataSouce: FileURLSubtitleDataSouce {
    func addCache(fileURL: URL, downloadURL: URL)
}

public protocol SearchSubtitleDataSouce: SubtitleDataSouce {
    func searchSubtitle(query: String?, languages: [String]) async throws
}
