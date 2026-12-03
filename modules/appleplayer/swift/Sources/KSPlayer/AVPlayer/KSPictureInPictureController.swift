//
//  KSPictureInPictureController.swift
//  KSPlayer
//
//  Created by kintan on 2023/1/28.
//

import AVKit

@available(tvOS 14.0, *)
public class KSPictureInPictureController: AVPictureInPictureController {
    private static var pipController: KSPictureInPictureController?
    private var originalViewController: UIViewController?
    private var view: KSPlayerLayer?
    private weak var viewController: UIViewController?
    private weak var presentingViewController: UIViewController?
    #if canImport(UIKit)
    private weak var navigationController: UINavigationController?
    #endif
    private(set) var didDismissUserInterface = false
    private var hasStartedPictureInPicture = false
    /// Test hooks observing UI dismissal and restore decisions without requiring
    /// a UIKit navigation hierarchy on macOS.
    var popsViewControllerForTesting: Bool?
    var onDismissUserInterfaceForTesting: (() -> Void)?
    var onRestoreUserInterfaceForTesting: (() -> Void)?

    private var shouldPopViewController: Bool {
        popsViewControllerForTesting ?? KSOptions.isPipPopViewController
    }

    func stop(restoreUserInterface: Bool) {
        // A failed start also lands here through `isPipActive = false`; it must
        // not unmute or start playback the user never asked for.
        let wasActive = isPictureInPictureActive || hasStartedPictureInPicture
        let hadDismissedUI = didDismissUserInterface
        hasStartedPictureInPicture = false
        didDismissUserInterface = false
        stopPictureInPicture()
        delegate = nil
        if KSPictureInPictureController.pipController === self {
            KSPictureInPictureController.pipController = nil
        }
        // Capture what the restore needs before clearing the properties.
        // Clearing them synchronously after scheduling made an off-main
        // restore find nil and give up.
        let original = originalViewController
        let controller = viewController
        let presenter = presentingViewController
        #if canImport(UIKit)
        let navigation = navigationController
        #endif
        let layer = view
        let restoreHook = onRestoreUserInterfaceForTesting
        originalViewController = nil
        viewController = nil
        presentingViewController = nil
        #if canImport(UIKit)
        navigationController = nil
        #endif
        view = nil
        guard shouldPopViewController else {
            return
        }
        if restoreUserInterface, wasActive || hadDismissedUI {
            #if canImport(UIKit)
            runOnMainThread {
                guard let controller, let original else { return }
                if let nav = controller as? UINavigationController,
                   nav.viewControllers.isEmpty || (nav.viewControllers.count == 1 && nav.viewControllers[0] != original)
                {
                    nav.viewControllers = [original]
                }
                if let navigation {
                    var viewControllers = navigation.viewControllers
                    if viewControllers.count > 1, let last = viewControllers.last, type(of: last) == type(of: controller) {
                        viewControllers[viewControllers.count - 1] = controller
                        navigation.viewControllers = viewControllers
                    }
                    if viewControllers.firstIndex(of: controller) == nil {
                        // 新的swiftUI push之后。view会变成是emptyView。所以页面就空白了。
                        navigation.pushViewController(controller, animated: true)
                    }
                } else {
                    presenter?.present(original, animated: true)
                }
            }
            #endif
            restoreHook?()
            if wasActive {
                layer?.player.isMuted = false
                layer?.play()
            }
        }
    }

    func start(view: KSPlayerLayer) {
        // The delegate has to be in place before the PiP window appears: the
        // didStart/restore callbacks of this very start would otherwise be
        // dropped, leaving the layer's isPipActive out of sync with the system.
        delegate = view
        self.view = view
        hasStartedPictureInPicture = false
        didDismissUserInterface = false
        startPictureInPicture()
    }

    /// Invoked once AVKit confirms PiP has started via
    /// `pictureInPictureControllerDidStartPictureInPicture`. Deferring UI
    /// dismissal until active start ensures a failed start never leaves the
    /// player UI popped or dismissed.
    func didStartPictureInPicture() {
        guard let view else { return }
        hasStartedPictureInPicture = true
        guard shouldPopViewController else {
            #if canImport(UIKit)
            // 直接退到后台
            runOnMainThread {
                UIControl().sendAction(#selector(URLSessionTask.suspend), to: UIApplication.shared, for: nil)
            }
            #endif
            return
        }
        guard !didDismissUserInterface else { return }
        didDismissUserInterface = true
        let previous = KSPictureInPictureController.pipController
        KSPictureInPictureController.pipController = self
        onDismissUserInterfaceForTesting?()
        #if canImport(UIKit)
        runOnMainThread { [weak self] in
            guard let self, self.view === view, let viewController = view.player.view?.viewController else { return }

            originalViewController = viewController
            if let navigationController = viewController.navigationController, navigationController.viewControllers.count == 1 {
                self.viewController = navigationController
            } else {
                self.viewController = viewController
            }
            navigationController = self.viewController?.navigationController
            if let pre = previous, pre !== self {
                view.player.isMuted = true
                pre.view?.isPipActive = false
            } else {
                if let navigationController {
                    navigationController.popViewController(animated: true)
                    #if os(iOS)
                    if navigationController.tabBarController != nil, navigationController.viewControllers.count == 1 {
                        DispatchQueue.main.async { [weak self] in
                            self?.navigationController?.setToolbarHidden(false, animated: true)
                        }
                    }
                    #endif
                } else {
                    presentingViewController = originalViewController?.presentingViewController
                    originalViewController?.dismiss(animated: true)
                }
            }
        }
        #endif
    }

    static func mute() {
        pipController?.view?.player.isMuted = true
    }
}
