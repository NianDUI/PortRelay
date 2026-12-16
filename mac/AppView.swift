import UniformTypeIdentifiers
import SwiftUI
import WebKit

struct Snapshot: Decodable {
    let pid:Int
}

final class Dashboard: ObservableObject {
    @Published var snapshot: Snapshot?
    @Published var message = "正在启动核心…"
    var url: URL?
    weak var page: WKWebView?
    private(set) var visible = false

    func setVisible(_ value: Bool) {
        guard visible != value else { return }
        visible = value
        syncSubscription()
    }
    func syncSubscription() {
        page?.evaluateJavaScript("window.setRelayVisible?.(\(visible))", completionHandler:nil)
    }
}

struct AppView: View {
    @ObservedObject var model: Dashboard
    let openLog, openFolder, disconnect, restart: () -> Void
    var body: some View {
        Group {
            if let url = model.url, let snapshot = model.snapshot {
                Editor(url:url, model:model).id(snapshot.pid).ignoresSafeArea()
            } else {
                VStack(spacing:16) {
                    Image(systemName:"network").font(.largeTitle).foregroundStyle(.secondary)
                    Text(model.message)
                    HStack {
                        Button("启动核心",action:restart)
                        Button("查看日志",action:openLog)
                        Button("配置目录",action:openFolder)
                    }
                }.frame(maxWidth:.infinity,maxHeight:.infinity)
            }
        }.frame(minWidth:840,minHeight:540)
    }
}

private struct Editor:NSViewRepresentable {
    let url: URL
    let model: Dashboard
    func makeCoordinator() -> Coordinator { Coordinator(url, model) }
    func makeNSView(context: Context) -> WKWebView {
        let config = WKWebViewConfiguration()
        // Wait for the native visibility state, even when a core restart reloads a closed window.
        config.userContentController.addUserScript(WKUserScript(source:"window.relaySuspended=true", injectionTime:.atDocumentStart, forMainFrameOnly:true))
        let view = WKWebView(frame:.zero, configuration:config)
        model.page = view
        view.uiDelegate = context.coordinator
        view.navigationDelegate = context.coordinator
        view.underPageBackgroundColor = .windowBackgroundColor
        view.load(URLRequest(url:URL(string:"/?app",relativeTo:url)!.absoluteURL))
        return view
    }
    func updateNSView(_ view:WKWebView,context:Context) {}
    final class Coordinator: NSObject, WKUIDelegate, WKNavigationDelegate {
        let base:URL
        weak var model: Dashboard?
        init(_ url:URL, _ model:Dashboard){base=url;self.model=model}
        func webView(_ webView:WKWebView, didFinish navigation:WKNavigation!) {
            if model?.page === webView { model?.syncSubscription() }
        }
        func webView(_ webView:WKWebView,decidePolicyFor action:WKNavigationAction,
                     decisionHandler:@escaping (WKNavigationActionPolicy)->Void) {
            let u=action.request.url
            if u?.absoluteString=="portrelay://install" && action.navigationType == .linkActivated {
                NSWorkspace.shared.open(base.appendingPathComponent("api/package"))
            }
            decisionHandler(u?.scheme==base.scheme && u?.host==base.host && u?.port==base.port ? .allow : .cancel)
        }
        func webView(_ webView:WKWebView,runJavaScriptConfirmPanelWithMessage message:String,
                     initiatedByFrame frame:WKFrameInfo,completionHandler:@escaping (Bool)->Void) {
            let alert=NSAlert()
            alert.messageText=message
            alert.addButton(withTitle:"取消")
            alert.addButton(withTitle:"确认")
            completionHandler(alert.runModal() == .alertSecondButtonReturn)
        }
        func webView(_ webView:WKWebView,runOpenPanelWith parameters:WKOpenPanelParameters,
                     initiatedByFrame frame:WKFrameInfo,completionHandler:@escaping ([URL]?)->Void) {
            let panel=NSOpenPanel()
            panel.allowedContentTypes=[.json]
            completionHandler(panel.runModal() == .OK ? panel.urls : nil)
        }
        func webView(_ webView:WKWebView,decidePolicyFor navigationResponse:WKNavigationResponse,
                     decisionHandler:@escaping (WKNavigationResponsePolicy)->Void) {
            decisionHandler(.allow)
        }
    }
}
