// Offline fallback for a label workstation with Swift and Core Image.
// Read the secret on stdin. Only the SVG goes to stdout.
import CoreImage
import Foundation

func svg(_ input: Data) -> String? {
    guard !input.isEmpty, input.count <= 512,
          let filter = CIFilter(name: "CIQRCodeGenerator") else { return nil }
    filter.setValue(input, forKey: "inputMessage")
    filter.setValue("M", forKey: "inputCorrectionLevel")
    guard let image = filter.outputImage else { return nil }
    let width = Int(image.extent.width)
    let context = CIContext(options: [.useSoftwareRenderer: true])
    var gray = [UInt8](repeating: 255, count: width * width)
    context.render(image, toBitmap: &gray, rowBytes: width, bounds: image.extent,
                   format: .L8, colorSpace: CGColorSpaceCreateDeviceGray())
    var path = ""
    for y in 0..<width {
        for x in 0..<width where gray[(width - 1 - y) * width + x] < 128 {
            path += "M\(x + 4) \(y + 4)h1v1h-1z"
        }
    }
    guard !path.isEmpty else { return nil }
    return """
    <svg xmlns="http://www.w3.org/2000/svg" width="40mm" height="40mm" viewBox="0 0 \(width + 8) \(width + 8)" shape-rendering="crispEdges">
    <rect width="100%" height="100%" fill="white"/>
    <path fill="black" d="\(path)"/>
    </svg>
    """
}

guard let code = svg(FileHandle.standardInput.readDataToEndOfFile()) else { exit(1) }
print(code)
